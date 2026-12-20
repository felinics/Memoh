package events_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	eventsingressv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/events/ingress/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/events/ingress/v1/eventsingressv1connect"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

func TestConnectIngressHandlerAuthorityAllowlistDeduplicationAndEnvelopeValidation(t *testing.T) {
	t.Parallel()

	internalSecret := config.NewSecret("test-internal-shared-secret")
	peerSecret := config.NewSecret("test-peer-agent-secret")
	enq := &jobstest.FakeEnqueuer{}
	handler := events.NewIngressHandler(enq, []events.IngressPeerPolicy{
		{
			Name:                "agent-core",
			SharedSecret:        peerSecret,
			AllowedSources:      []string{"agent-core"},
			AllowedTypePrefixes: []string{"agentcore."},
		},
	})

	router := httpkit.NewRouter()
	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_INTERNAL, rpckit.NewInternalServerInterceptor(internalSecret))
	reg.Use(rpckit.NewAuthInterceptor(reg))
	events.MountIngressService(reg, router, handler)
	if err := reg.ValidateAllAnnotated(); err != nil {
		t.Fatalf("ValidateAllAnnotated: %v", err)
	}

	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)

	makeTransport := func(peerName string, tok config.Secret) *events.ConnectTransport {
		t.Helper()
		cliCfg := rpckit.DefaultClientConfig(srv.URL)
		cliCfg.SharedSecret = internalSecret
		tr, err := events.NewConnectTransport(
			peerName,
			events.OutboundPeerConfig{
				Name:              "control-plane",
				Client:            cliCfg,
				PeerToken:         tok,
				EventTypePrefixes: []string{"agentcore."},
			},
			events.WithConnectHTTPClient(srv.Client()),
		)
		if err != nil {
			t.Fatalf("NewConnectTransport: %v", err)
		}
		return tr
	}

	// 1. Authorized peer publishes valid tenant event -> accepted and enqueued once as LocalOnly=true.
	validTransport := makeTransport("agent-core", peerSecret)
	tenantID := uuid.NewV7()
	eventID := uuid.NewV7()
	evt := events.StoredEvent{
		ID:          eventID,
		Source:      "agent-core",
		Type:        "agentcore.run.completed.v1",
		Scope:       events.ScopeTenant,
		TenantID:    tenantID,
		Subject:     "run_123",
		OccurredAt:  time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC),
		TraceParent: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
		TraceState:  "k=v",
		RequestID:   "req_01",
		Payload:     []byte(`{"run_id":"run_123","future_extra":"ignored"}`),
	}
	if err := validTransport.Publish(t.Context(), evt); err != nil {
		t.Fatalf("authorized Publish failed: %v", err)
	}
	// Duplicate push with the same EventID is idempotently deduplicated at ingress.
	if err := validTransport.Publish(t.Context(), evt); err != nil {
		t.Fatalf("duplicate authorized Publish failed: %v", err)
	}
	if len(enq.Enqueued()) != 1 {
		t.Fatalf("enqueued count = %d, want 1 (idempotent ingress dedup)", len(enq.Enqueued()))
	}
	outbox, ok := enq.Enqueued()[0].Args.(events.OutboxEventJobArgs)
	if !ok {
		t.Fatalf("enqueued args = %T, want OutboxEventJobArgs", enq.Enqueued()[0].Args)
	}
	if !outbox.LocalOnly || outbox.EventID != eventID || outbox.Scope != events.ScopeTenant || outbox.TenantID != tenantID || outbox.TraceState != "k=v" {
		t.Fatalf("unexpected enqueued OutboxEventJobArgs: %+v", outbox)
	}

	// 2. Spoofing a disallowed event type prefix (e.g. iam.user.deleted.v1) fails closed with PermissionDenied (Terminal).
	spoofType := evt
	spoofType.ID = uuid.NewV7()
	spoofType.Type = "iam.user.deleted.v1"
	spoofType.Scope = events.ScopeGlobal
	spoofType.TenantID = uuid.Nil()
	if err := validTransport.Publish(t.Context(), spoofType); !events.IsTerminal(err) || connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("spoofed event type err = %v (code=%v), want Terminal PermissionDenied", err, connect.CodeOf(err))
	}

	// 3. Spoofing a disallowed source fails closed with PermissionDenied (Terminal).
	spoofSource := evt
	spoofSource.ID = uuid.NewV7()
	spoofSource.Source = "domains/iam"
	if err := validTransport.Publish(t.Context(), spoofSource); !events.IsTerminal(err) || connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("spoofed source err = %v (code=%v), want Terminal PermissionDenied", err, connect.CodeOf(err))
	}

	// 4. Wrong per-peer token fails closed with PermissionDenied (Terminal).
	wrongTokTransport := makeTransport("agent-core", config.NewSecret("wrong-secret"))
	if err := wrongTokTransport.Publish(t.Context(), evt); !events.IsTerminal(err) || connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("wrong peer token err = %v (code=%v), want Terminal PermissionDenied", err, connect.CodeOf(err))
	}

	// 5. Unknown peer name fails closed with PermissionDenied (Terminal).
	unknownPeerTransport := makeTransport("untrusted-peer", peerSecret)
	if err := unknownPeerTransport.Publish(t.Context(), evt); !events.IsTerminal(err) || connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("unknown peer err = %v (code=%v), want Terminal PermissionDenied", err, connect.CodeOf(err))
	}

	// 6. Direct raw ConnectRPC call with invalid scope (UNSPECIFIED) is rejected with InvalidArgument.
	rawCliCfg := rpckit.DefaultClientConfig(srv.URL)
	rawCliCfg.SharedSecret = internalSecret
	rawClient := eventsingressv1connect.NewEventIngressServiceClient(
		rpckit.NewClientWithInterceptors(srv.Client(), srv.URL, []connect.ClientInterceptor{rpckit.NewClientInterceptor(rawCliCfg)}),
	)
	callCtx, info := connect.NewClientContext(t.Context())
	info.RequestHeader().Set(events.HeaderEventPeer, "agent-core")
	info.RequestHeader().Set(events.HeaderEventPeerAuth, peerSecret.ExposeSecret())
	_, err := rawClient.Deliver(callCtx, &eventsingressv1.DeliverRequest{
		SpecVersion: events.CloudEventsSpecVersion,
		EventId:     uuid.NewV7().String(),
		Source:      "agent-core",
		EventType:   "agentcore.run.started.v1",
		Scope:       eventsingressv1.EventScope_EVENT_SCOPE_UNSPECIFIED,
		PayloadJson: []byte(`{}`),
	})
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("unspecified scope Deliver code = %v (err=%v), want InvalidArgument", connect.CodeOf(err), err)
	}

	// Still only the 1 legitimate event was enqueued!
	if len(enq.Enqueued()) != 1 {
		t.Fatalf("rejected calls enqueued extra jobs: got %d, want 1", len(enq.Enqueued()))
	}
}

func TestConnectIngressHandlerEmptyPolicyFailsClosed(t *testing.T) {
	t.Parallel()

	internalSecret := config.NewSecret("test-internal-shared-secret")
	enq := &jobstest.FakeEnqueuer{}
	handler := events.NewIngressHandler(enq, nil)

	router := httpkit.NewRouter()
	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_INTERNAL, rpckit.NewInternalServerInterceptor(internalSecret))
	reg.Use(rpckit.NewAuthInterceptor(reg))
	events.MountIngressService(reg, router, handler)

	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)

	cliCfg := rpckit.DefaultClientConfig(srv.URL)
	cliCfg.SharedSecret = internalSecret
	tr, err := events.NewConnectTransport(
		"agent-core",
		events.OutboundPeerConfig{
			Name:              "control-plane",
			Client:            cliCfg,
			EventTypePrefixes: []string{"agentcore."},
		},
		events.WithConnectHTTPClient(srv.Client()),
	)
	if err != nil {
		t.Fatalf("NewConnectTransport: %v", err)
	}

	err = tr.Publish(t.Context(), events.StoredEvent{
		ID:      uuid.NewV7(),
		Source:  "agent-core",
		Type:    "agentcore.run.completed.v1",
		Scope:   events.ScopeGlobal,
		Payload: []byte(`{}`),
	})
	if !events.IsTerminal(err) || connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("empty allowlist err = %v (code=%v), want Terminal PermissionDenied", err, connect.CodeOf(err))
	}
	if len(enq.Enqueued()) != 0 {
		t.Fatalf("empty allowlist enqueued %d jobs, want 0", len(enq.Enqueued()))
	}
}

func TestPeerDeliverWorkerCancelsTerminalAndRetriesTransient(t *testing.T) {
	t.Parallel()

	enq := &jobstest.FakeEnqueuer{}
	transientAttempts := 0
	terminalAttempts := 0

	peers := map[string]events.EventTransport{
		"flaky-peer": &stubPeerTransport{
			onPublish: func(context.Context, events.StoredEvent) error {
				transientAttempts++
				if transientAttempts == 1 {
					return errors.New("temporary 503 unavailable")
				}
				return nil
			},
		},
		"rejecting-peer": &stubPeerTransport{
			onPublish: func(context.Context, events.StoredEvent) error {
				terminalAttempts++
				return events.Terminal(errors.New("permission denied by remote allowlist"))
			},
		},
	}

	jobReg := jobs.NewRegistry()
	events.RegisterPeerDeliverTask(jobReg, jobs.Queue{}, peers)
	if err := jobReg.Validate(10 * time.Minute); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	payload, _ := json.Marshal(map[string]string{"ok": "1"})
	if _, err := enq.Insert(t.Context(), events.PeerDeliverJobArgs{
		PeerName:  "flaky-peer",
		EventID:   uuid.NewV7(),
		Source:    "domains/iam",
		EventType: "iam.user.created.v1",
		Scope:     events.ScopeGlobal,
		Payload:   payload,
	}, nil); err != nil {
		t.Fatalf("Insert flaky: %v", err)
	}
	if _, err := enq.Insert(t.Context(), events.PeerDeliverJobArgs{
		PeerName:  "rejecting-peer",
		EventID:   uuid.NewV7(),
		Source:    "domains/iam",
		EventType: "iam.user.created.v1",
		Scope:     events.ScopeGlobal,
		Payload:   payload,
	}, nil); err != nil {
		t.Fatalf("Insert rejecting: %v", err)
	}

	_, err := jobstest.Drain(t.Context(), jobReg, enq, 10)
	if !jobs.IsCancel(err) || !events.IsTerminal(err) {
		t.Fatalf("Drain err = %v, want Cancel(Terminal(...)) from rejecting-peer", err)
	}
	if transientAttempts != 2 {
		t.Fatalf("flaky-peer attempts = %d, want 2 (1 transient retry + success)", transientAttempts)
	}
	if terminalAttempts != 1 {
		t.Fatalf("rejecting-peer attempts = %d, want 1 (cancelled immediately on Terminal error)", terminalAttempts)
	}
}

func TestTransportContractSuiteConnectIngressStack(t *testing.T) {
	t.Parallel()

	eventstest.RunTransportContractSuite(t, func(t *testing.T) eventstest.TransportContractHarness {
		t.Helper()

		internalSecret := config.NewSecret("contract-internal-token")
		peerSecret := config.NewSecret("contract-peer-token")
		enq := &jobstest.FakeEnqueuer{}
		subReg := events.NewSubscriberRegistry()
		txRunner := &stubTransactor{pgxStub: newInboxPgxStub()}

		// Configure an outbound peer on the receiver's RelayWorker matching the same prefix
		// to prove that ingress LocalOnly=true prevents ping-pong loops.
		var outboundRelays atomic.Int64
		loopbackPeer := &stubPeerTransport{
			onPublish: func(context.Context, events.StoredEvent) error {
				outboundRelays.Add(1)
				return nil
			},
		}
		outboundCfg := events.OutboundPeerConfig{
			Name:              "agent-core",
			Client:            rpckit.DefaultClientConfig("http://127.0.0.1:19090"),
			EventTypePrefixes: []string{"agentcore."},
		}

		var discarded atomic.Int64
		deliverW := events.NewDeliverWorker(txRunner, subReg)
		deliverSpec := deliverW.TaskSpec()
		origDiscard := deliverSpec.OnDiscard
		deliverSpec.OnDiscard = func(ctx context.Context, job jobs.Job[events.DeliverEventJobArgs], lastErr error) error {
			discarded.Add(1)
			return origDiscard(ctx, job, lastErr)
		}

		jobReg := jobs.NewRegistry()
		events.RegisterRelayTask(jobReg, jobs.Queue{}, txRunner, enq, subReg, events.WithRelayPeers([]events.OutboundPeerConfig{outboundCfg}))
		jobReg.DefineQueueIfAbsent(events.DefaultQueue, events.DefaultDeliverQueueWorkers)
		jobs.RegisterTask(jobReg, deliverSpec)
		events.RegisterPeerDeliverTask(jobReg, jobs.Queue{}, map[string]events.EventTransport{"agent-core": loopbackPeer})

		ingressHandler := events.NewIngressHandler(enq, []events.IngressPeerPolicy{{
			Name:                "agent-core",
			SharedSecret:        peerSecret,
			AllowedSources:      []string{"agent-core"},
			AllowedTypePrefixes: []string{"agentcore."},
		}})
		router := httpkit.NewRouter()
		rpcReg := rpckit.NewRegistrar(commonv1.Plane_PLANE_INTERNAL, rpckit.NewInternalServerInterceptor(internalSecret))
		rpcReg.Use(rpckit.NewAuthInterceptor(rpcReg))
		events.MountIngressService(rpcReg, router, ingressHandler)

		srv := httptest.NewServer(router)
		t.Cleanup(srv.Close)

		cliCfg := rpckit.DefaultClientConfig(srv.URL)
		cliCfg.SharedSecret = internalSecret
		tr, err := events.NewConnectTransport(
			"agent-core",
			events.OutboundPeerConfig{
				Name:              "control-plane",
				Client:            cliCfg,
				PeerToken:         peerSecret,
				EventTypePrefixes: []string{"agentcore."},
			},
			events.WithConnectHTTPClient(srv.Client()),
			events.WithConnectSubscriberRegistry(subReg),
		)
		if err != nil {
			t.Fatalf("NewConnectTransport: %v", err)
		}

		return eventstest.TransportContractHarness{
			Transport: tr,
			Drain: func(ctx context.Context) error {
				_, drainErr := jobstest.Drain(ctx, jobReg, enq, 32)
				return drainErr
			},
			DeliverToUnregistered: func(ctx context.Context, consumerName string, evt events.StoredEvent) error {
				args := events.DeliverEventJobArgs{
					ConsumerName: consumerName,
					EventID:      evt.ID,
					Source:       evt.Source,
					EventType:    evt.Type,
					Scope:        evt.Scope,
					TenantID:     evt.TenantID,
					Subject:      evt.Subject,
					OccurredAt:   evt.OccurredAt,
					TraceParent:  evt.TraceParent,
					TraceState:   evt.TraceState,
					RequestID:    evt.RequestID,
					Payload:      evt.Payload,
				}
				if _, insErr := enq.Insert(ctx, args, nil); insErr != nil {
					return insErr
				}
				return deliverW.Handle(ctx, jobs.Job[events.DeliverEventJobArgs]{
					Args:        args,
					Attempt:     1,
					MaxAttempts: events.DefaultDeliverMaxAttempts,
				})
			},
			OutboundRelayCount: func() int { return int(outboundRelays.Load()) },
			DiscardedCount:     func() int { return int(discarded.Load()) },
		}
	})
}

func TestConnectIngressRejectsNULBytesAndTrailingJSONTokens(t *testing.T) {
	t.Parallel()

	internalSecret := config.NewSecret("test-internal-shared-secret")
	peerSecret := config.NewSecret("test-peer-agent-secret")
	enq := &jobstest.FakeEnqueuer{}
	handler := events.NewIngressHandler(enq, []events.IngressPeerPolicy{{
		Name:                "agent-core",
		SharedSecret:        peerSecret,
		AllowedSources:      []string{"agent-core"},
		AllowedTypePrefixes: []string{"agentcore."},
	}})

	router := httpkit.NewRouter()
	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_INTERNAL, rpckit.NewInternalServerInterceptor(internalSecret))
	reg.Use(rpckit.NewAuthInterceptor(reg))
	events.MountIngressService(reg, router, handler)

	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)

	cliCfg := rpckit.DefaultClientConfig(srv.URL)
	cliCfg.SharedSecret = internalSecret
	rawClient := eventsingressv1connect.NewEventIngressServiceClient(
		rpckit.NewClientWithInterceptors(srv.Client(), srv.URL, []connect.ClientInterceptor{rpckit.NewClientInterceptor(cliCfg)}),
	)
	tr, err := events.NewConnectTransport(
		"agent-core",
		events.OutboundPeerConfig{
			Name:              "control-plane",
			Client:            cliCfg,
			PeerToken:         peerSecret,
			EventTypePrefixes: []string{"agentcore."},
		},
		events.WithConnectHTTPClient(srv.Client()),
	)
	if err != nil {
		t.Fatalf("NewConnectTransport: %v", err)
	}

	rawCases := []struct {
		name    string
		payload []byte
	}{
		{name: "nul_in_string_value", payload: []byte(`{"k":"a\u0000b"}`)},
		{name: "nul_in_object_key", payload: []byte(`{"k\u0000ey":"v"}`)},
		{name: "nul_in_nested_array", payload: []byte(`{"items":["ok","bad\u0000item"]}`)},
		{name: "trailing_object", payload: []byte(`{"a":1}{"b":2}`)},
		{name: "trailing_scalar", payload: []byte(`{"a":1} 2`)},
		{name: "whitespace_only", payload: []byte("   \n\t ")},
	}
	for _, tc := range rawCases {
		callCtx, info := connect.NewClientContext(t.Context())
		info.RequestHeader().Set(events.HeaderEventPeer, "agent-core")
		info.RequestHeader().Set(events.HeaderEventPeerAuth, peerSecret.ExposeSecret())
		_, deliverErr := rawClient.Deliver(callCtx, &eventsingressv1.DeliverRequest{
			SpecVersion: events.CloudEventsSpecVersion,
			EventId:     uuid.NewV7().String(),
			Source:      "agent-core",
			EventType:   "agentcore.run.completed.v1",
			Scope:       eventsingressv1.EventScope_EVENT_SCOPE_GLOBAL,
			PayloadJson: tc.payload,
		})
		if connect.CodeOf(deliverErr) != connect.CodeInvalidArgument {
			t.Fatalf("raw Deliver %s: code = %v (err=%v), want InvalidArgument", tc.name, connect.CodeOf(deliverErr), deliverErr)
		}
	}

	for _, tc := range rawCases[:3] {
		pubErr := tr.Publish(t.Context(), events.StoredEvent{
			ID:         uuid.NewV7(),
			Source:     "agent-core",
			Type:       "agentcore.run.completed.v1",
			Scope:      events.ScopeGlobal,
			OccurredAt: time.Now().UTC(),
			Payload:    tc.payload,
		})
		if !events.IsTerminal(pubErr) || connect.CodeOf(pubErr) != connect.CodeInvalidArgument {
			t.Fatalf("ConnectTransport.Publish %s: err = %v (code=%v), want Terminal InvalidArgument", tc.name, pubErr, connect.CodeOf(pubErr))
		}
	}

	if len(enq.Enqueued()) != 0 {
		t.Fatalf("poison payloads enqueued %d jobs, want 0", len(enq.Enqueued()))
	}
}

func TestConnectTransportValidationAndOutboxSourceUniquenessTag(t *testing.T) {
	t.Parallel()

	// 1. Outbound peer without client.shared_secret fails fast at transport construction.
	if _, err := events.NewConnectTransport("agent-core", events.OutboundPeerConfig{
		Name:              "control-plane",
		Client:            rpckit.DefaultClientConfig("http://127.0.0.1:19090"),
		EventTypePrefixes: []string{"agentcore."},
	}); err == nil {
		t.Fatal("expected NewConnectTransport with empty client.shared_secret to fail")
	}

	// 2. ConnectTransport.Publish rejects empty/whitespace Source with Terminal ErrInvalidEvent before any network I/O.
	var requests atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	cliCfg := rpckit.DefaultClientConfig(srv.URL)
	cliCfg.SharedSecret = config.NewSecret("test-internal-shared-secret")
	tr, err := events.NewConnectTransport(
		"agent-core",
		events.OutboundPeerConfig{
			Name:              "control-plane",
			Client:            cliCfg,
			EventTypePrefixes: []string{"agentcore."},
		},
		events.WithConnectHTTPClient(srv.Client()),
	)
	if err != nil {
		t.Fatalf("NewConnectTransport: %v", err)
	}
	for _, emptySource := range []string{"", "   "} {
		pubErr := tr.Publish(t.Context(), events.StoredEvent{
			ID:      uuid.NewV7(),
			Source:  emptySource,
			Type:    "agentcore.run.completed.v1",
			Scope:   events.ScopeGlobal,
			Payload: []byte(`{}`),
		})
		if !events.IsTerminal(pubErr) || !errors.Is(pubErr, events.ErrInvalidEvent) {
			t.Fatalf("Publish(source=%q) err = %v, want Terminal ErrInvalidEvent", emptySource, pubErr)
		}
	}
	if requests.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests when Source is empty, got %d", requests.Load())
	}

	// 3. OutboxEventJobArgs.Source carries river:"unique" for CloudEvents v1.0 (source, id) identity.
	field, ok := reflect.TypeFor[events.OutboxEventJobArgs]().FieldByName("Source")
	if !ok {
		t.Fatal("OutboxEventJobArgs missing Source field")
	}
	if tag := field.Tag.Get("river"); tag != "unique" {
		t.Fatalf("OutboxEventJobArgs.Source river tag = %q, want %q", tag, "unique")
	}
}

func TestConnectIngressRejectsUntrimmedSourceAndEventTypeAndCompactsPayload(t *testing.T) {
	t.Parallel()

	internalSecret := config.NewSecret("test-internal-shared-secret")
	peerSecret := config.NewSecret("test-peer-agent-secret")
	enq := &jobstest.FakeEnqueuer{}
	handler := events.NewIngressHandler(enq, []events.IngressPeerPolicy{{
		Name:                "agentcore",
		SharedSecret:        peerSecret,
		AllowedSources:      []string{"memoh.agentcore"},
		AllowedTypePrefixes: []string{"agentcore."},
	}})

	router := httpkit.NewRouter()
	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_INTERNAL, rpckit.NewInternalServerInterceptor(internalSecret))
	reg.Use(rpckit.NewAuthInterceptor(reg))
	events.MountIngressService(reg, router, handler)

	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)

	cliCfg := rpckit.DefaultClientConfig(srv.URL)
	cliCfg.SharedSecret = internalSecret
	rawClient := eventsingressv1connect.NewEventIngressServiceClient(
		rpckit.NewClientWithInterceptors(srv.Client(), srv.URL, []connect.ClientInterceptor{rpckit.NewClientInterceptor(cliCfg)}),
	)

	// 1. Untrimmed source or event_type must fail closed with PermissionDenied and 0 enqueued jobs.
	whitespaceCases := []struct {
		name      string
		source    string
		eventType string
	}{
		{name: "leading_space_event_type", source: "memoh.agentcore", eventType: " agentcore.x.v1"},
		{name: "trailing_space_event_type", source: "memoh.agentcore", eventType: "agentcore.x.v1 "},
		{name: "padded_source", source: " memoh.agentcore ", eventType: "agentcore.x.v1"},
		{name: "leading_space_source", source: " memoh.agentcore", eventType: "agentcore.x.v1"},
		{name: "trailing_space_source", source: "memoh.agentcore ", eventType: "agentcore.x.v1"},
	}
	for _, tc := range whitespaceCases {
		callCtx, info := connect.NewClientContext(t.Context())
		info.RequestHeader().Set(events.HeaderEventPeer, "agentcore")
		info.RequestHeader().Set(events.HeaderEventPeerAuth, peerSecret.ExposeSecret())
		_, err := rawClient.Deliver(callCtx, &eventsingressv1.DeliverRequest{
			SpecVersion: events.CloudEventsSpecVersion,
			EventId:     uuid.NewV7().String(),
			Source:      tc.source,
			EventType:   tc.eventType,
			Scope:       eventsingressv1.EventScope_EVENT_SCOPE_GLOBAL,
			PayloadJson: []byte(`{"ok":true}`),
		})
		if connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("%s: Deliver code = %v (err=%v), want PermissionDenied", tc.name, connect.CodeOf(err), err)
		}
	}
	if len(enq.Enqueued()) != 0 {
		t.Fatalf("untrimmed ingress calls enqueued %d jobs, want 0", len(enq.Enqueued()))
	}

	// 2. Wire payload > 4096 B is still rejected with InvalidArgument even if whitespace makes its compact form <= 4096 B.
	oversizedWire := []byte(`{"p": "` + strings.Repeat("a", events.MaxPayloadBytes-8) + `"}`)
	if len(oversizedWire) != events.MaxPayloadBytes+1 {
		t.Fatalf("oversizedWire len = %d, want %d", len(oversizedWire), events.MaxPayloadBytes+1)
	}
	overCtx, overInfo := connect.NewClientContext(t.Context())
	overInfo.RequestHeader().Set(events.HeaderEventPeer, "agentcore")
	overInfo.RequestHeader().Set(events.HeaderEventPeerAuth, peerSecret.ExposeSecret())
	if _, err := rawClient.Deliver(overCtx, &eventsingressv1.DeliverRequest{
		SpecVersion: events.CloudEventsSpecVersion,
		EventId:     uuid.NewV7().String(),
		Source:      "memoh.agentcore",
		EventType:   "agentcore.boundary.wire.v1",
		Scope:       eventsingressv1.EventScope_EVENT_SCOPE_GLOBAL,
		PayloadJson: oversizedWire,
	}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("oversized wire payload code = %v (err=%v), want InvalidArgument", connect.CodeOf(err), err)
	}
	if len(enq.Enqueued()) != 0 {
		t.Fatalf("oversized wire payload enqueued %d jobs, want 0", len(enq.Enqueued()))
	}

	// 3. Valid pretty-printed JSON <= 4096 B is compacted before enqueuing OutboxEventJobArgs.
	prettyCtx, prettyInfo := connect.NewClientContext(t.Context())
	prettyInfo.RequestHeader().Set(events.HeaderEventPeer, "agentcore")
	prettyInfo.RequestHeader().Set(events.HeaderEventPeerAuth, peerSecret.ExposeSecret())
	if _, err := rawClient.Deliver(prettyCtx, &eventsingressv1.DeliverRequest{
		SpecVersion: events.CloudEventsSpecVersion,
		EventId:     uuid.NewV7().String(),
		Source:      "memoh.agentcore",
		EventType:   "agentcore.compact.v1",
		Scope:       eventsingressv1.EventScope_EVENT_SCOPE_GLOBAL,
		PayloadJson: []byte(" { \"a\" : 1 , \"b\" : [ 2 , 3 ] } "),
	}); err != nil {
		t.Fatalf("valid pretty JSON Deliver failed: %v", err)
	}
	if len(enq.Enqueued()) != 1 {
		t.Fatalf("enqueued jobs = %d, want 1", len(enq.Enqueued()))
	}
	outbox, ok := enq.Enqueued()[0].Args.(events.OutboxEventJobArgs)
	if !ok {
		t.Fatalf("enqueued args = %T, want OutboxEventJobArgs", enq.Enqueued()[0].Args)
	}
	if string(outbox.Payload) != `{"a":1,"b":[2,3]}` {
		t.Fatalf("enqueued OutboxEventJobArgs.Payload = %q, want canonical compact JSON %q", string(outbox.Payload), `{"a":1,"b":[2,3]}`)
	}
}

func TestIngressHandlerTopologyStampsExpectedConsumersForSkewProtection(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	internalSecret := config.NewSecret("test-internal-shared-secret")
	peerSecret := config.NewSecret("test-peer-agent-secret")

	regV2 := events.NewSubscriberRegistry()
	regV2.Register(events.Subscriber{
		Name:       "sub.z",
		EventTypes: []string{"agentcore.run.completed.v1"},
		Handler:    events.EffectHandler(func(context.Context, events.StoredEvent) error { return nil }),
	})
	regV2.Register(events.Subscriber{
		Name:       "sub.a",
		EventTypes: []string{"agentcore.run.completed.v1"},
		Handler:    events.EffectHandler(func(context.Context, events.StoredEvent) error { return nil }),
	})

	enq := &jobstest.FakeEnqueuer{}
	handler := events.NewIngressHandler(
		enq,
		[]events.IngressPeerPolicy{{
			Name:                "agentcore",
			SharedSecret:        peerSecret,
			AllowedSources:      []string{"memoh.agentcore"},
			AllowedTypePrefixes: []string{"agentcore."},
		}},
		events.WithIngressTopology(regV2),
	)

	router := httpkit.NewRouter()
	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_INTERNAL, rpckit.NewInternalServerInterceptor(internalSecret))
	reg.Use(rpckit.NewAuthInterceptor(reg))
	events.MountIngressService(reg, router, handler)

	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)

	cliCfg := rpckit.DefaultClientConfig(srv.URL)
	cliCfg.SharedSecret = internalSecret
	rawClient := eventsingressv1connect.NewEventIngressServiceClient(
		rpckit.NewClientWithInterceptors(srv.Client(), srv.URL, []connect.ClientInterceptor{rpckit.NewClientInterceptor(cliCfg)}),
	)

	callCtx, info := connect.NewClientContext(ctx)
	info.RequestHeader().Set(events.HeaderEventPeer, "agentcore")
	info.RequestHeader().Set(events.HeaderEventPeerAuth, peerSecret.ExposeSecret())
	if _, err := rawClient.Deliver(callCtx, &eventsingressv1.DeliverRequest{
		SpecVersion: events.CloudEventsSpecVersion,
		EventId:     uuid.NewV7().String(),
		Source:      "memoh.agentcore",
		EventType:   "agentcore.run.completed.v1",
		Scope:       eventsingressv1.EventScope_EVENT_SCOPE_GLOBAL,
		PayloadJson: []byte(`{"ok":true}`),
	}); err != nil {
		t.Fatalf("Deliver failed: %v", err)
	}

	if len(enq.Enqueued()) != 1 {
		t.Fatalf("enqueued count = %d, want 1", len(enq.Enqueued()))
	}
	outbox, ok := enq.Enqueued()[0].Args.(events.OutboxEventJobArgs)
	if !ok {
		t.Fatalf("enqueued args = %T, want OutboxEventJobArgs", enq.Enqueued()[0].Args)
	}
	if !outbox.LocalOnly {
		t.Fatal("expected ingress OutboxEventJobArgs.LocalOnly = true")
	}
	if !slices.Equal(outbox.ExpectedConsumers, []string{"sub.a", "sub.z"}) {
		t.Fatalf("ExpectedConsumers = %v, want sorted [sub.a sub.z]", outbox.ExpectedConsumers)
	}

	// An older vN RelayWorker missing sub.z MUST snooze instead of completing and dropping sub.z.
	regV1 := events.NewSubscriberRegistry()
	regV1.Register(events.Subscriber{
		Name:       "sub.a",
		EventTypes: []string{"agentcore.run.completed.v1"},
		Handler:    events.EffectHandler(func(context.Context, events.StoredEvent) error { return nil }),
	})
	v1Enq := &jobstest.FakeEnqueuer{}
	relayV1 := events.NewRelayWorker(nil, v1Enq, regV1, events.WithRelaySkewSnooze(2*time.Second, 3))
	if err := relayV1.Handle(ctx, jobs.Job[events.OutboxEventJobArgs]{Args: outbox}); !jobs.IsSnooze(err) {
		t.Fatalf("older RelayWorker on ingress skewed event err = %v, want jobs.Snooze", err)
	}
	if len(v1Enq.Items) != 0 {
		t.Fatalf("older RelayWorker must not partially fan out before skew snooze budget expires, got %d items", len(v1Enq.Items))
	}
}
