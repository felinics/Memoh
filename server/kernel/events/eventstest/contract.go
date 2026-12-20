package eventstest

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/events"
)

const (
	defaultMemoryMaxAttempts = 5
	contractPeerSource       = "agent-core"
	contractAllowedType      = "agentcore.run.completed.v1"
	contractSpoofedSource    = "domains/identity"
	contractSpoofedType      = "identity.user.deleted.v1"
)

var _ events.EventTransport = (*MemoryTransport)(nil)

type memorySub struct {
	consumerName string
	eventTypes   []string
	handle       func(context.Context, events.StoredEvent) error
}

type memoryDelivery struct {
	consumerName string
	evt          events.StoredEvent
	attempts     int
}

// MemoryTransport is an in-memory reference implementation of events.EventTransport supporting
// fail-closed peer authority allowlists, error-driven retries/terminal cancellation, and ingress loop prevention.
type MemoryTransport struct {
	mu          sync.Mutex
	maxAttempts int
	policy      *events.IngressPeerPolicy
	subs        []memorySub
	queue       []memoryDelivery
	discarded   int
	relayCount  int
}

// TransportContractHarness binds a concrete EventTransport under test with hooks for draining,
// rolling-upgrade missing-subscriber checks, peer authority spoofing checks, and loop prevention checks.
type TransportContractHarness struct {
	// Transport is the concrete EventTransport implementation under test.
	Transport events.EventTransport
	// Drain flushes queued deliveries to completion (required for queue-backed transports).
	Drain func(ctx context.Context) error
	// DeliverToUnregistered attempts one delivery for a not-yet-registered consumer and returns the attempt error.
	// It must leave the delivery retryable (non-terminal) so a subsequent registration + Drain succeeds.
	DeliverToUnregistered func(ctx context.Context, consumerName string, evt events.StoredEvent) error
	// PublishSpoofed attempts to publish an unauthorized (source, eventType) pair via the restricted peer transport.
	// Defaults to Transport.Publish when nil.
	PublishSpoofed func(ctx context.Context, evt events.StoredEvent) error
	// OutboundRelayCount returns how many ingress-delivered events were forwarded back out to remote peers.
	OutboundRelayCount func() int
	// DiscardedCount returns how many deliveries were permanently discarded/cancelled.
	DiscardedCount func() int
}

// TransportContractFactory builds a fresh isolated TransportContractHarness for each subtest.
type TransportContractFactory func(t *testing.T) TransportContractHarness

// NewMemoryTransport constructs an in-memory EventTransport enforcing optional fail-closed authority policy.
func NewMemoryTransport(policy *events.IngressPeerPolicy) *MemoryTransport {
	var cloned *events.IngressPeerPolicy
	if policy != nil {
		cp := *policy
		cp.AllowedSources = slices.Clone(policy.AllowedSources)
		cp.AllowedTypePrefixes = slices.Clone(policy.AllowedTypePrefixes)
		cloned = &cp
	}
	return &MemoryTransport{
		maxAttempts: defaultMemoryMaxAttempts,
		policy:      cloned,
	}
}

// Publish validates evt and the configured peer authority policy, then queues deliveries for matching subscribers.
func (m *MemoryTransport) Publish(_ context.Context, evt events.StoredEvent) error {
	if err := evt.Validate(); err != nil {
		return events.Terminal(err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.policy != nil && !m.policy.Authorizes(evt.Source, evt.Type) {
		return events.Terminal(fmt.Errorf("eventstest: peer authority denied (%q, %q)", evt.Source, evt.Type))
	}
	for _, sub := range m.subs {
		if len(sub.eventTypes) == 0 || slices.Contains(sub.eventTypes, evt.Type) {
			m.queue = append(m.queue, memoryDelivery{
				consumerName: sub.consumerName,
				evt:          cloneStoredEvent(evt),
			})
		}
	}
	return nil
}

// EnqueueForConsumer queues evt targeting a specific consumerName to simulate in-flight deliveries during rolling upgrades.
func (m *MemoryTransport) EnqueueForConsumer(consumerName string, evt events.StoredEvent) error {
	if err := evt.Validate(); err != nil {
		return events.Terminal(err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.queue = append(m.queue, memoryDelivery{
		consumerName: strings.TrimSpace(consumerName),
		evt:          cloneStoredEvent(evt),
	})
	return nil
}

// Subscribe attaches an error-driven consumer handler and returns a close function that unregisters it.
func (m *MemoryTransport) Subscribe(
	_ context.Context,
	spec events.TransportSubSpec,
	handle func(context.Context, events.StoredEvent) error,
) (func(context.Context) error, error) {
	name := strings.TrimSpace(spec.ConsumerName)
	if name == "" {
		return nil, errors.New("eventstest: Subscribe requires non-empty ConsumerName")
	}
	if handle == nil {
		return nil, errors.New("eventstest: Subscribe requires non-nil handler")
	}
	m.mu.Lock()
	m.subs = append(m.subs, memorySub{
		consumerName: name,
		eventTypes:   slices.Clone(spec.EventTypes),
		handle:       handle,
	})
	m.mu.Unlock()
	return func(context.Context) error {
		m.mu.Lock()
		m.subs = slices.DeleteFunc(m.subs, func(s memorySub) bool { return s.consumerName == name })
		m.mu.Unlock()
		return nil
	}, nil
}

// Drain executes queued deliveries with error-driven semantics:
//   - nil completes delivery
//   - events.IsTerminal(err) immediately discards without retrying
//   - transient errors (including events.ErrSubscriberNotFound) retry up to maxAttempts
func (m *MemoryTransport) Drain(ctx context.Context) error {
	var terminalErrs []error
	for {
		item, ok := m.popNext()
		if !ok {
			return errors.Join(terminalErrs...)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		err := m.dispatchOne(ctx, item)
		if err == nil {
			continue
		}
		item.attempts++
		if events.IsTerminal(err) || item.attempts >= m.maxAttempts {
			m.mu.Lock()
			m.discarded++
			m.mu.Unlock()
			terminalErrs = append(terminalErrs, err)
			continue
		}
		m.mu.Lock()
		m.queue = append(m.queue, item)
		m.mu.Unlock()
	}
}

// DrainOnce attempts each currently queued delivery exactly once, requeuing retryable failures
// (including ErrSubscriberNotFound) without exhausting attempts in a single pass.
func (m *MemoryTransport) DrainOnce(ctx context.Context) error {
	m.mu.Lock()
	batch := slices.Clone(m.queue)
	m.queue = nil
	m.mu.Unlock()

	var retryable []memoryDelivery
	var errs []error
	for _, item := range batch {
		err := m.dispatchOne(ctx, item)
		if err == nil {
			continue
		}
		item.attempts++
		errs = append(errs, err)
		if events.IsTerminal(err) || item.attempts >= m.maxAttempts {
			m.mu.Lock()
			m.discarded++
			m.mu.Unlock()
			continue
		}
		retryable = append(retryable, item)
	}
	if len(retryable) > 0 {
		m.mu.Lock()
		m.queue = append(retryable, m.queue...)
		m.mu.Unlock()
	}
	return errors.Join(errs...)
}

// DiscardedCount returns the number of permanently discarded deliveries.
func (m *MemoryTransport) DiscardedCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.discarded
}

// OutboundRelayCount returns the number of inbound events re-relayed to remote peers (always 0).
func (m *MemoryTransport) OutboundRelayCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.relayCount
}

func (m *MemoryTransport) popNext() (memoryDelivery, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.queue) == 0 {
		return memoryDelivery{}, false
	}
	item := m.queue[0]
	m.queue = m.queue[1:]
	return item, true
}

func (m *MemoryTransport) dispatchOne(ctx context.Context, item memoryDelivery) error {
	m.mu.Lock()
	var handler func(context.Context, events.StoredEvent) error
	for _, sub := range m.subs {
		if sub.consumerName == item.consumerName && (len(sub.eventTypes) == 0 || slices.Contains(sub.eventTypes, item.evt.Type)) {
			handler = sub.handle
			break
		}
	}
	m.mu.Unlock()
	if handler == nil {
		return fmt.Errorf("%w: (%q, %q)", events.ErrSubscriberNotFound, item.consumerName, item.evt.Type)
	}
	return handler(ctx, item.evt)
}

func cloneStoredEvent(evt events.StoredEvent) events.StoredEvent {
	evt.Payload = slices.Clone(evt.Payload)
	return evt
}

// RunTransportContractSuite runs the canonical certification suite for any EventTransport implementation:
//   - unknown_json_field_tolerance: additive schema fields decode cleanly without breaking consumers
//   - terminal_error_cancellation_and_transient_retry: Terminal errors cancel on attempt 1 while transient errors retry
//   - missing_subscriber_retryability: ErrSubscriberNotFound stays retryable across rolling N / N+1 upgrades
//   - peer_authority_spoofing_rejected: unauthorized source/type combinations fail closed as Terminal rejections
//   - ingress_loop_prevention: ingress-received events deliver locally and never re-relay back to remote peers
func RunTransportContractSuite(t *testing.T, factory TransportContractFactory) {
	t.Helper()
	if factory == nil {
		t.Fatal("eventstest: RunTransportContractSuite requires a non-nil factory")
	}

	t.Run("unknown_json_field_tolerance", func(t *testing.T) {
		runUnknownJSONFieldToleranceTest(t, factory)
	})
	t.Run("terminal_error_cancellation_and_transient_retry", func(t *testing.T) {
		runTerminalAndTransientTest(t, factory)
	})
	t.Run("missing_subscriber_retryability", func(t *testing.T) {
		runMissingSubscriberRetryTest(t, factory)
	})
	t.Run("peer_authority_spoofing_rejected", func(t *testing.T) {
		runPeerAuthoritySpoofingTest(t, factory)
	})
	t.Run("ingress_loop_prevention", func(t *testing.T) {
		runIngressLoopPreventionTest(t, factory)
	})
}

func runUnknownJSONFieldToleranceTest(t *testing.T, factory TransportContractFactory) {
	t.Helper()
	h := factory(t)

	type knownPayload struct {
		RunID string `json:"run_id"`
	}
	var got knownPayload
	var gotTraceState string
	closeSub, err := h.Transport.Subscribe(t.Context(), events.TransportSubSpec{
		ConsumerName: "contract.unknown_fields",
		EventTypes:   []string{contractAllowedType},
	}, func(_ context.Context, evt events.StoredEvent) error {
		gotTraceState = evt.TraceState
		return json.Unmarshal(evt.Payload, &got)
	})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	t.Cleanup(func() { _ = closeSub(context.WithoutCancel(t.Context())) })

	evt := newContractTenantEvent(contractPeerSource, []byte(`{"run_id":"run_42","future_additive_field":"keep_rolling","nested":{"v":2}}`))
	evt.TraceState = "vendor=ok"
	if err := h.Transport.Publish(t.Context(), evt); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if h.Drain != nil {
		if err := h.Drain(t.Context()); err != nil {
			t.Fatalf("Drain: %v", err)
		}
	}
	if got.RunID != "run_42" || gotTraceState != "vendor=ok" {
		t.Fatalf("decoded payload/tracestate = (%+v, %q), want (run_42, vendor=ok)", got, gotTraceState)
	}
}

func runTerminalAndTransientTest(t *testing.T, factory TransportContractFactory) {
	t.Helper()
	h := factory(t)

	transientCalls := 0
	closeTransient, err := h.Transport.Subscribe(t.Context(), events.TransportSubSpec{
		ConsumerName: "contract.transient",
		EventTypes:   []string{contractAllowedType},
	}, func(context.Context, events.StoredEvent) error {
		transientCalls++
		if transientCalls == 1 {
			return errors.New("temporary downstream timeout")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Subscribe(transient): %v", err)
	}
	t.Cleanup(func() { _ = closeTransient(context.WithoutCancel(t.Context())) })

	terminalCalls := 0
	permErr := errors.New("unsupported major event schema version")
	closeTerminal, err := h.Transport.Subscribe(t.Context(), events.TransportSubSpec{
		ConsumerName: "contract.terminal",
		EventTypes:   []string{contractAllowedType},
	}, func(context.Context, events.StoredEvent) error {
		terminalCalls++
		return events.Terminal(permErr)
	})
	if err != nil {
		t.Fatalf("Subscribe(terminal): %v", err)
	}
	t.Cleanup(func() { _ = closeTerminal(context.WithoutCancel(t.Context())) })

	evt := newContractTenantEvent(contractPeerSource, []byte(`{"run_id":"run_term"}`))
	if err := h.Transport.Publish(t.Context(), evt); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if h.Drain != nil {
		drainErr := h.Drain(t.Context())
		if !events.IsTerminal(drainErr) || !errors.Is(drainErr, permErr) {
			t.Fatalf("Drain err = %v, want Terminal(permErr)", drainErr)
		}
	}
	if transientCalls != 2 {
		t.Fatalf("transient consumer calls = %d, want 2 (retried once then succeeded)", transientCalls)
	}
	if terminalCalls != 1 {
		t.Fatalf("terminal consumer calls = %d, want 1 (cancelled immediately without retry)", terminalCalls)
	}
	if h.DiscardedCount != nil && h.DiscardedCount() != 1 {
		t.Fatalf("DiscardedCount() = %d, want 1", h.DiscardedCount())
	}
}

func runMissingSubscriberRetryTest(t *testing.T, factory TransportContractFactory) {
	t.Helper()
	h := factory(t)
	if h.DeliverToUnregistered == nil {
		t.Fatal("eventstest: TransportContractHarness.DeliverToUnregistered is required")
	}

	const rollingConsumer = "contract.rolling_v2_consumer"
	evt := newContractTenantEvent(contractPeerSource, []byte(`{"run_id":"run_roll"}`))

	// Attempt before subscriber is registered (simulating N worker picking up N+1 job):
	// MUST return retryable ErrSubscriberNotFound, NOT Terminal!
	firstErr := h.DeliverToUnregistered(t.Context(), rollingConsumer, evt)
	if !errors.Is(firstErr, events.ErrSubscriberNotFound) {
		t.Fatalf("DeliverToUnregistered err = %v, want ErrSubscriberNotFound", firstErr)
	}
	if events.IsTerminal(firstErr) {
		t.Fatalf("ErrSubscriberNotFound must remain retryable (non-terminal), got %v", firstErr)
	}
	if h.DiscardedCount != nil && h.DiscardedCount() != 0 {
		t.Fatalf("DiscardedCount() = %d after missing subscriber attempt, want 0", h.DiscardedCount())
	}

	// Now N+1 worker registers the consumer and retries cleanly.
	delivered := 0
	closeSub, err := h.Transport.Subscribe(t.Context(), events.TransportSubSpec{
		ConsumerName: rollingConsumer,
		EventTypes:   []string{contractAllowedType},
	}, func(context.Context, events.StoredEvent) error {
		delivered++
		return nil
	})
	if err != nil {
		t.Fatalf("Subscribe(rolling): %v", err)
	}
	t.Cleanup(func() { _ = closeSub(context.WithoutCancel(t.Context())) })

	if h.Drain != nil {
		if err := h.Drain(t.Context()); err != nil {
			t.Fatalf("Drain after rolling upgrade registration: %v", err)
		}
	}
	if delivered != 1 {
		t.Fatalf("rolling consumer delivered = %d, want 1", delivered)
	}
}

func runPeerAuthoritySpoofingTest(t *testing.T, factory TransportContractFactory) {
	t.Helper()
	h := factory(t)

	spoofedCalls := 0
	closeSub, err := h.Transport.Subscribe(t.Context(), events.TransportSubSpec{
		ConsumerName: "contract.spoof_guard",
		EventTypes:   []string{contractSpoofedType, contractAllowedType},
	}, func(context.Context, events.StoredEvent) error {
		spoofedCalls++
		return nil
	})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	t.Cleanup(func() { _ = closeSub(context.WithoutCancel(t.Context())) })

	publishSpoof := h.PublishSpoofed
	if publishSpoof == nil {
		publishSpoof = h.Transport.Publish
	}

	// 1. Disallowed event type prefix with allowed source must fail closed as Terminal.
	badTypeEvt := events.StoredEvent{
		ID:         uuid.NewV7(),
		Source:     contractPeerSource,
		Type:       contractSpoofedType,
		Scope:      events.ScopeGlobal,
		OccurredAt: time.Now().UTC(),
		Payload:    []byte(`{}`),
	}
	if err := publishSpoof(t.Context(), badTypeEvt); !events.IsTerminal(err) {
		t.Fatalf("spoofed event type err = %v, want Terminal rejection", err)
	}

	// 2. Disallowed source with allowed event type must fail closed as Terminal.
	badSourceEvt := newContractTenantEvent(contractSpoofedSource, []byte(`{}`))
	if err := publishSpoof(t.Context(), badSourceEvt); !events.IsTerminal(err) {
		t.Fatalf("spoofed source err = %v, want Terminal rejection", err)
	}

	if h.Drain != nil {
		if err := h.Drain(t.Context()); err != nil {
			t.Fatalf("Drain after spoof rejections: %v", err)
		}
	}
	if spoofedCalls != 0 {
		t.Fatalf("spoofed events reached subscriber %d times, want 0", spoofedCalls)
	}
}

func runIngressLoopPreventionTest(t *testing.T, factory TransportContractFactory) {
	t.Helper()
	h := factory(t)

	localDelivered := 0
	closeSub, err := h.Transport.Subscribe(t.Context(), events.TransportSubSpec{
		ConsumerName: "contract.local_loop_guard",
		EventTypes:   []string{contractAllowedType},
	}, func(context.Context, events.StoredEvent) error {
		localDelivered++
		return nil
	})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	t.Cleanup(func() { _ = closeSub(context.WithoutCancel(t.Context())) })

	evt := newContractTenantEvent(contractPeerSource, []byte(`{"run_id":"run_loop"}`))
	if err := h.Transport.Publish(t.Context(), evt); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if h.Drain != nil {
		if err := h.Drain(t.Context()); err != nil {
			t.Fatalf("Drain: %v", err)
		}
	}
	if localDelivered != 1 {
		t.Fatalf("localDelivered = %d, want 1", localDelivered)
	}
	if h.OutboundRelayCount != nil && h.OutboundRelayCount() != 0 {
		t.Fatalf("OutboundRelayCount() = %d, want 0 (ingress events must never re-relay back to peers)", h.OutboundRelayCount())
	}
}

func newContractTenantEvent(source string, payload []byte) events.StoredEvent {
	tenantID := uuid.NewV7()
	return events.StoredEvent{
		ID:         uuid.NewV7(),
		Source:     source,
		Type:       contractAllowedType,
		Scope:      events.ScopeTenant,
		TenantID:   tenantID,
		Subject:    tenantID.String(),
		OccurredAt: time.Now().UTC(),
		Payload:    payload,
	}
}
