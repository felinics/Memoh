// Package events provides CloudEvents v1.0 transactional domain event publishing, single-job outbox relay,
// idempotent subscriber dispatch over sys_event_inbox, and an error-driven cross-process EventTransport seam.
package events

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"uuid"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

const (
	// QueueEventRelay is the fast-polling River queue dedicated to 1-to-1 transactional outbox relay jobs.
	QueueEventRelay = "event_relay"
	// DefaultQueue is the default River queue for isolated per-subscriber and per-peer delivery jobs.
	DefaultQueue = "domain_events"
	// DefaultRelayQueueWorkers is the default worker concurrency for QueueEventRelay.
	DefaultRelayQueueWorkers = 4
	// DefaultDeliverQueueWorkers is the default worker concurrency for DefaultQueue.
	DefaultDeliverQueueWorkers = 8
	// DefaultRelayFetchPollInterval is the fast poll cadence for QueueEventRelay.
	DefaultRelayFetchPollInterval = 50 * time.Millisecond
	// DefaultRelayFetchCooldown is the fetch cooldown for QueueEventRelay.
	DefaultRelayFetchCooldown = 10 * time.Millisecond
	// MaxPayloadBytes enforces the Thin Event JSON payload ceiling (4 KiB) embedded in outbox jobs.
	// Payloads exceeding this ceiling fail fast at publish and ingress time instead of bloating public.river_job.
	MaxPayloadBytes = 4096
	// OutboxEventJobKind is the canonical River job kind identifier for single-job transactional outbox relay.
	OutboxEventJobKind = "kernel.event_relay"
	// DeliverEventJobKind is the canonical River job kind identifier for per-subscriber domain event delivery.
	DeliverEventJobKind = "kernel.domain_event_deliver"
	// PeerDeliverJobKind is the canonical River job kind identifier for per-peer remote event push delivery.
	PeerDeliverJobKind = "kernel.event_peer_deliver"
	// CloudEventsSpecVersion is the canonical CloudEvents specification version carried on wire envelopes.
	CloudEventsSpecVersion = "1.0"
	// CloudEventsDataContentType is the canonical media type for thin JSON CloudEvents payloads.
	CloudEventsDataContentType = "application/json"

	defaultInboxSchema    = "public"
	eventsScopeName       = "github.com/felinics/memoh/v2/server/kernel/events"
	metricEventsPublished = "events.published"
	metricUnitEvent       = "{event}"
	attrEventSource       = "source"
	attrEventType         = "event_type"
	traceParentHeader     = "traceparent"
	traceStateHeader      = "tracestate"
	scopeStringTenant     = "tenant"
	scopeStringGlobal     = "global"
)

// Supported domain event scopes.
const (
	// ScopeUnspecified is the invalid zero value that fails closed during publish, relay, and ingress validation.
	ScopeUnspecified Scope = iota
	// ScopeTenant scopes an event to a specific non-nil tenant identifier.
	ScopeTenant
	// ScopeGlobal scopes an event to the platform or account level with uuid.Nil() TenantID.
	ScopeGlobal
)

var (
	_ jobs.ScopedJobArgs = OutboxEventJobArgs{}
	_ jobs.ScopedJobArgs = DeliverEventJobArgs{}
	_ jobs.ScopedJobArgs = PeerDeliverJobArgs{}

	pgIdentifierRegex = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

	// ErrPublisherNotConfigured indicates TxPublisher was constructed without a jobs.Enqueuer.
	ErrPublisherNotConfigured = errors.New("events: publisher requires non-nil enqueuer")
	// ErrPayloadTooLarge indicates the serialized domain event payload exceeds MaxPayloadBytes.
	ErrPayloadTooLarge = errors.New("events: payload exceeds max thin event size")
	// ErrInvalidScope indicates an event has ScopeUnspecified, an unknown scope, or a mismatched TenantID.
	ErrInvalidScope = errors.New("events: invalid event scope")
	// ErrInvalidEvent indicates a domain event envelope failed structural validation.
	ErrInvalidEvent = errors.New("events: invalid domain event")
	// ErrTerminal marks an event delivery failure as permanently non-retryable.
	// Workers immediately cancel jobs returning a terminal error (invoking OnDiscard) without retrying.
	ErrTerminal = errors.New("events: terminal delivery error")
	// ErrRelayTopologySkew indicates a RelayWorker lacks one or more subscribers or peers expected by the
	// publishing topology after exhausting its rolling-upgrade snooze window.
	ErrRelayTopologySkew = errors.New("events: relay worker missing expected subscribers or peers")
)

// Scope explicitly classifies whether a domain event is tenant-scoped or global.
// The zero value (ScopeUnspecified) fails closed during validation.
type Scope uint8

type terminalError struct {
	err error
}

// Envelope represents a CloudEvents v1.0 domain event published atomically inside a DB transaction.
type Envelope struct {
	// ID uniquely identifies the event; zero generates a UUIDv7.
	ID uuid.UUID
	// Source identifies the producing domain or module.
	Source string
	// Type is the versioned CloudEvents event type (e.g. "iam.tenant.created.v1").
	Type string
	// Scope explicitly classifies the event as tenant-scoped or global (zero fails closed).
	Scope Scope
	// TenantID scopes the event to a tenant when Scope is ScopeTenant, or uuid.Nil() for ScopeGlobal.
	TenantID uuid.UUID
	// Subject identifies the primary entity within the event source.
	Subject string
	// Time records when the event occurred (defaults to current UTC time).
	Time time.Time
	// TraceParent carries the W3C traceparent context for asynchronous span linking.
	TraceParent string
	// TraceState carries the optional W3C tracestate context for distributed trace propagation.
	TraceState string
	// RequestID carries the originating req_ request correlation identifier.
	RequestID string
	// Data holds the JSON-serializable thin event payload (must stay within MaxPayloadBytes).
	Data any
}

// OutboxEventJobArgs is the single canonical transactional outbox job enqueued per published or
// ingress-received domain event on QueueEventRelay.
type OutboxEventJobArgs struct {
	// EventID uniquely identifies the published CloudEvent for inbox and ingress deduplication.
	EventID uuid.UUID `json:"event_id" river:"unique"`
	// Source identifies the producing domain or module (scoped with EventID per CloudEvents v1.0 identity).
	Source string `json:"source,omitzero" river:"unique"`
	// EventType is the versioned CloudEvents event type.
	EventType string `json:"event_type"`
	// Scope explicitly classifies the event as tenant-scoped or global.
	Scope Scope `json:"scope"`
	// TenantID scopes the event to a tenant when Scope is ScopeTenant, or uuid.Nil() for ScopeGlobal.
	TenantID uuid.UUID `json:"tenant_id"`
	// Subject identifies the primary entity within the event source.
	Subject string `json:"subject,omitzero"`
	// OccurredAt is the UTC timestamp of the original domain event.
	OccurredAt time.Time `json:"occurred_at"`
	// TraceParent carries the original publisher W3C traceparent for asynchronous span linking.
	TraceParent string `json:"traceparent,omitzero"`
	// TraceState carries the optional publisher W3C tracestate context.
	TraceState string `json:"tracestate,omitzero"`
	// RequestID carries the originating req_ request correlation identifier.
	RequestID string `json:"request_id,omitzero"`
	// LocalOnly marks events ingested from a remote peer so RelayWorker delivers only locally and never re-relays to peers.
	LocalOnly bool `json:"local_only,omitzero" river:"unique"`
	// ExpectedConsumers optionally stamps the sorted local subscriber names expected by the publishing
	// topology for EventType. When non-empty, RelayWorker verifies every named subscriber is locally
	// registered before completing or inlining the job, snoozing under rolling-upgrade skew instead
	// of silently dropping events for newly introduced subscribers.
	ExpectedConsumers []string `json:"expected_consumers,omitzero"`
	// ExpectedPeers optionally stamps the sorted outbound peer names expected by the publishing topology
	// for non-LocalOnly events so older workers snooze instead of silently omitting newly configured peers.
	ExpectedPeers []string `json:"expected_peers,omitzero"`
	// Payload carries the thin zero-PII JSON event bytes bounded by MaxPayloadBytes.
	Payload jsontext.Value `json:"payload,omitempty" jobs:"opaque" reason:"zero-PII thin CloudEvent payload bounded to 4 KiB"`
}

// DeliverEventJobArgs is the isolated per-subscriber River delivery job enqueued by RelayWorker on DefaultQueue.
type DeliverEventJobArgs struct {
	// ConsumerName identifies the target registered subscriber.
	ConsumerName string `json:"consumer_name" river:"unique"`
	// EventID uniquely identifies the published CloudEvent for sys_event_inbox deduplication.
	EventID uuid.UUID `json:"event_id" river:"unique"`
	// Source identifies the producing domain or module.
	Source string `json:"source,omitzero"`
	// EventType is the versioned CloudEvents event type.
	EventType string `json:"event_type"`
	// Scope explicitly classifies the event as tenant-scoped or global.
	Scope Scope `json:"scope"`
	// TenantID scopes the delivery to a tenant when Scope is ScopeTenant, or uuid.Nil() for ScopeGlobal.
	TenantID uuid.UUID `json:"tenant_id"`
	// Subject identifies the primary entity within the event source.
	Subject string `json:"subject,omitzero"`
	// OccurredAt is the UTC timestamp of the original domain event.
	OccurredAt time.Time `json:"occurred_at"`
	// TraceParent carries the original publisher W3C traceparent for asynchronous span linking.
	TraceParent string `json:"traceparent,omitzero"`
	// TraceState carries the optional publisher W3C tracestate context.
	TraceState string `json:"tracestate,omitzero"`
	// RequestID carries the originating req_ request correlation identifier.
	RequestID string `json:"request_id,omitzero"`
	// Payload carries the thin zero-PII JSON event bytes bounded by MaxPayloadBytes.
	Payload jsontext.Value `json:"payload,omitempty" jobs:"opaque" reason:"zero-PII thin CloudEvent payload bounded to 4 KiB"`
}

// PeerDeliverJobArgs is the isolated per-peer River delivery job enqueued by RelayWorker on DefaultQueue.
type PeerDeliverJobArgs struct {
	// PeerName identifies the configured outbound peer target.
	PeerName string `json:"peer_name" river:"unique"`
	// EventID uniquely identifies the published CloudEvent.
	EventID uuid.UUID `json:"event_id" river:"unique"`
	// Source identifies the producing domain or module.
	Source string `json:"source,omitzero"`
	// EventType is the versioned CloudEvents event type.
	EventType string `json:"event_type"`
	// Scope explicitly classifies the event as tenant-scoped or global.
	Scope Scope `json:"scope"`
	// TenantID scopes the delivery to a tenant when Scope is ScopeTenant, or uuid.Nil() for ScopeGlobal.
	TenantID uuid.UUID `json:"tenant_id"`
	// Subject identifies the primary entity within the event source.
	Subject string `json:"subject,omitzero"`
	// OccurredAt is the UTC timestamp of the original domain event.
	OccurredAt time.Time `json:"occurred_at"`
	// TraceParent carries the original publisher W3C traceparent for asynchronous span linking.
	TraceParent string `json:"traceparent,omitzero"`
	// TraceState carries the optional publisher W3C tracestate context.
	TraceState string `json:"tracestate,omitzero"`
	// RequestID carries the originating req_ request correlation identifier.
	RequestID string `json:"request_id,omitzero"`
	// Payload carries the thin zero-PII JSON event bytes bounded by MaxPayloadBytes.
	Payload jsontext.Value `json:"payload,omitempty" jobs:"opaque" reason:"zero-PII thin CloudEvent payload bounded to 4 KiB"`
}

// Publisher atomically records a CloudEvents domain event into the transactional outbox inside tx.
type Publisher interface {
	// PublishTx validates evt and atomically enqueues one canonical outbox relay job inside tx.
	PublishTx(ctx context.Context, tx db.WriteTx, evt Envelope) error
}

// PublisherOption customizes TxPublisher construction.
type PublisherOption func(*TxPublisher)

type publishTopology struct {
	subscribers *SubscriberRegistry
	peers       []OutboundPeerConfig
}

// TxPublisher uses River's transactional queue as a subscriber-agnostic 1-to-1 outbox,
// atomically enqueuing exactly one OutboxEventJobArgs per published event on the caller's active DB transaction.
type TxPublisher struct {
	enqueuer         jobs.Enqueuer
	meterProvider    metric.MeterProvider
	publishedCounter metric.Int64Counter
	now              func() time.Time
	topology         atomic.Pointer[publishTopology]
}

// Error returns the wrapped underlying error text.
func (e *terminalError) Error() string {
	return e.err.Error()
}

// Unwrap exposes both ErrTerminal and the underlying cause for errors.Is and errors.AsType inspection.
func (e *terminalError) Unwrap() []error {
	return []error{ErrTerminal, e.err}
}

// Terminal wraps err as permanently non-retryable so workers cancel delivery immediately and invoke OnDiscard.
// Passing nil returns ErrTerminal directly.
func Terminal(err error) error {
	if err == nil {
		return ErrTerminal
	}
	if errors.Is(err, ErrTerminal) {
		return err
	}
	return &terminalError{err: err}
}

// IsTerminal reports whether err marks a permanently non-retryable event delivery failure.
func IsTerminal(err error) bool {
	return errors.Is(err, ErrTerminal)
}

// String returns the canonical wire string representation of s ("tenant", "global", or "").
func (s Scope) String() string {
	switch s {
	case ScopeTenant:
		return scopeStringTenant
	case ScopeGlobal:
		return scopeStringGlobal
	case ScopeUnspecified:
		return ""
	default:
		return ""
	}
}

// Valid reports whether s is an explicitly supported event scope (ScopeTenant or ScopeGlobal).
func (s Scope) Valid() bool {
	return s == ScopeTenant || s == ScopeGlobal
}

// MarshalText encodes s as its canonical textual representation for JSON and wire headers.
func (s Scope) MarshalText() ([]byte, error) {
	switch s {
	case ScopeTenant:
		return []byte(scopeStringTenant), nil
	case ScopeGlobal:
		return []byte(scopeStringGlobal), nil
	case ScopeUnspecified:
		return []byte(""), nil
	default:
		return nil, fmt.Errorf("%w: unsupported scope %d", ErrInvalidScope, s)
	}
}

// UnmarshalText decodes a canonical textual scope value into s.
func (s *Scope) UnmarshalText(text []byte) error {
	switch strings.ToLower(strings.TrimSpace(string(text))) {
	case "":
		*s = ScopeUnspecified
		return nil
	case scopeStringTenant:
		*s = ScopeTenant
		return nil
	case scopeStringGlobal:
		*s = ScopeGlobal
		return nil
	default:
		return fmt.Errorf("%w: unknown scope %q", ErrInvalidScope, string(text))
	}
}

// WithPublisherMeterProvider overrides the OTel MeterProvider used by TxPublisher.
func WithPublisherMeterProvider(mp metric.MeterProvider) PublisherOption {
	return func(p *TxPublisher) {
		if mp != nil {
			p.meterProvider = mp
		}
	}
}

// WithPublisherClock overrides the clock used by TxPublisher when Envelope.Time is zero.
func WithPublisherClock(now func() time.Time) PublisherOption {
	return func(p *TxPublisher) {
		if now != nil {
			p.now = now
		}
	}
}

// WithPublisherTopology binds the publisher's subscriber registry and outbound peer routing rules so
// each published OutboxEventJobArgs stamps the expected consumer and peer names for rolling-upgrade skew protection.
func WithPublisherTopology(subscribers *SubscriberRegistry, peers []OutboundPeerConfig) PublisherOption {
	return func(p *TxPublisher) {
		p.SetTopology(subscribers, peers)
	}
}

// NewTxPublisher constructs a subscriber-agnostic transactional Publisher backed by River's outbox queue.
func NewTxPublisher(enqueuer jobs.Enqueuer, opts ...PublisherOption) *TxPublisher {
	p := &TxPublisher{
		enqueuer: enqueuer,
		now:      func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	mp := p.meterProvider
	if mp == nil {
		mp = otel.GetMeterProvider()
	}
	cnt, err := mp.Meter(eventsScopeName).Int64Counter(
		metricEventsPublished,
		metric.WithUnit(metricUnitEvent),
		metric.WithDescription("Count of published domain events."),
	)
	if err != nil {
		otel.Handle(fmt.Errorf("events: create published counter: %w", err))
	} else {
		p.publishedCounter = cnt
	}
	return p
}

// SetTopology updates the subscriber registry and outbound peer routing rules consulted by PublishTx
// when stamping ExpectedConsumers and ExpectedPeers onto OutboxEventJobArgs.
func (p *TxPublisher) SetTopology(subscribers *SubscriberRegistry, peers []OutboundPeerConfig) {
	if p == nil {
		return
	}
	if subscribers == nil && len(peers) == 0 {
		p.topology.Store(nil)
		return
	}
	var resolvedPeers []OutboundPeerConfig
	if len(peers) > 0 {
		resolvedPeers = make([]OutboundPeerConfig, len(peers))
		for i, peer := range peers {
			resolvedPeers[i] = peer.resolve()
		}
	}
	p.topology.Store(&publishTopology{
		subscribers: subscribers,
		peers:       resolvedPeers,
	})
}

// CaptureTraceParent returns explicit if non-empty, or extracts the active W3C traceparent from ctx.
func CaptureTraceParent(ctx context.Context, explicit string) string {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return trimmed
	}
	if ctx == nil {
		return ""
	}
	carrier := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(ctx, carrier)
	return carrier.Get(traceParentHeader)
}

// CaptureTraceState returns explicit if non-empty, or extracts the active W3C tracestate from ctx.
func CaptureTraceState(ctx context.Context, explicit string) string {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return trimmed
	}
	if ctx == nil {
		return ""
	}
	carrier := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(ctx, carrier)
	return carrier.Get(traceStateHeader)
}

// Kind returns the canonical River job kind identifier for single-job transactional outbox relay.
func (OutboxEventJobArgs) Kind() string { return OutboxEventJobKind }

// InsertPolicy declares the canonical fast-polling River queue and attempt budget for outbox relay jobs.
func (OutboxEventJobArgs) InsertPolicy() jobs.InsertOpts {
	return jobs.InsertOpts{
		Queue:       QueueEventRelay,
		MaxAttempts: DefaultDeliverMaxAttempts,
	}
}

// LogScope exposes the non-zero tenant identifier for worker trace attributes and structured logs.
func (a OutboxEventJobArgs) LogScope() (string, string) {
	if a.TenantID == uuid.Nil() {
		return "", ""
	}
	return a.TenantID.String(), ""
}

// Kind returns the canonical River job kind identifier for per-subscriber domain event delivery.
func (DeliverEventJobArgs) Kind() string { return DeliverEventJobKind }

// InsertPolicy declares the canonical River queue and attempt budget for domain event deliveries.
func (DeliverEventJobArgs) InsertPolicy() jobs.InsertOpts {
	return jobs.InsertOpts{
		Queue:       DefaultQueue,
		MaxAttempts: DefaultDeliverMaxAttempts,
	}
}

// LogScope exposes the non-zero tenant identifier for worker trace attributes and structured logs.
func (a DeliverEventJobArgs) LogScope() (string, string) {
	if a.TenantID == uuid.Nil() {
		return "", ""
	}
	return a.TenantID.String(), ""
}

// Kind returns the canonical River job kind identifier for per-peer remote event push delivery.
func (PeerDeliverJobArgs) Kind() string { return PeerDeliverJobKind }

// InsertPolicy declares the canonical River queue and attempt budget for outbound peer deliveries.
func (PeerDeliverJobArgs) InsertPolicy() jobs.InsertOpts {
	return jobs.InsertOpts{
		Queue:       DefaultQueue,
		MaxAttempts: DefaultDeliverMaxAttempts,
	}
}

// LogScope exposes the non-zero tenant identifier for worker trace attributes and structured logs.
func (a PeerDeliverJobArgs) LogScope() (string, string) {
	if a.TenantID == uuid.Nil() {
		return "", ""
	}
	return a.TenantID.String(), ""
}

// PublishTx validates the CloudEvents envelope, scope/tenant invariants, and 4 KiB payload ceiling,
// then atomically enqueues one canonical OutboxEventJobArgs inside tx.
func (p *TxPublisher) PublishTx(ctx context.Context, tx db.WriteTx, evt Envelope) error {
	if p == nil || p.enqueuer == nil {
		return ErrPublisherNotConfigured
	}
	if tx == nil {
		return fmt.Errorf("%w: non-nil db.WriteTx is required", ErrInvalidEvent)
	}
	prepared, args, err := p.prepareOutboxJob(ctx, evt)
	if err != nil {
		return err
	}
	if _, err := p.enqueuer.InsertTx(ctx, tx, args, nil); err != nil {
		return fmt.Errorf("events: enqueue outbox relay (%s): %w", prepared.Type, err)
	}
	p.recordPublished(ctx, prepared)
	return nil
}

func (p *TxPublisher) prepareOutboxJob(ctx context.Context, evt Envelope) (Envelope, OutboxEventJobArgs, error) {
	evt = prepareEnvelope(ctx, evt, p.now)
	if err := validateEventTypeAndScope(evt.Type, evt.Scope, evt.TenantID); err != nil {
		return evt, OutboxEventJobArgs{}, err
	}
	payload, err := json.Marshal(evt.Data)
	if err != nil {
		return evt, OutboxEventJobArgs{}, fmt.Errorf("events: marshal payload (%s): %w", evt.Type, err)
	}
	if len(payload) > MaxPayloadBytes {
		return evt, OutboxEventJobArgs{}, fmt.Errorf("%w (%s: %d > %d bytes)", ErrPayloadTooLarge, evt.Type, len(payload), MaxPayloadBytes)
	}

	expectedConsumers, expectedPeers := p.expectedTargetsFor(evt.Type)

	return evt, OutboxEventJobArgs{
		EventID:           evt.ID,
		Source:            evt.Source,
		EventType:         evt.Type,
		Scope:             evt.Scope,
		TenantID:          evt.TenantID,
		Subject:           evt.Subject,
		OccurredAt:        evt.Time,
		TraceParent:       evt.TraceParent,
		TraceState:        evt.TraceState,
		RequestID:         evt.RequestID,
		LocalOnly:         false,
		ExpectedConsumers: expectedConsumers,
		ExpectedPeers:     expectedPeers,
		Payload:           jsontext.Value(payload),
	}, nil
}

func (p *TxPublisher) expectedTargetsFor(eventType string) ([]string, []string) {
	if p == nil {
		return nil, nil
	}
	topo := p.topology.Load()
	if topo == nil {
		return nil, nil
	}
	consumers := expectedConsumersFor(topo.subscribers, eventType)
	var peers []string
	for _, peer := range topo.peers {
		if peer.MatchesType(eventType) {
			if name := strings.TrimSpace(peer.Name); name != "" {
				peers = append(peers, name)
			}
		}
	}
	if len(peers) > 0 {
		slices.Sort(peers)
		peers = slices.Compact(peers)
	}
	return consumers, peers
}

func expectedConsumersFor(reg *SubscriberRegistry, eventType string) []string {
	if reg == nil {
		return nil
	}
	subs := reg.SubscribersFor(eventType)
	if len(subs) == 0 {
		return nil
	}
	consumers := make([]string, 0, len(subs))
	for _, sub := range subs {
		if name := strings.TrimSpace(sub.Name); name != "" {
			consumers = append(consumers, name)
		}
	}
	if len(consumers) == 0 {
		return nil
	}
	slices.Sort(consumers)
	return slices.Compact(consumers)
}

func (p *TxPublisher) recordPublished(ctx context.Context, evt Envelope) {
	if p == nil || p.publishedCounter == nil || ctx == nil {
		return
	}
	p.publishedCounter.Add(
		ctx,
		1,
		metric.WithAttributes(
			attribute.String(attrEventSource, evt.Source),
			attribute.String(attrEventType, evt.Type),
		),
	)
}

func validateEventTypeAndScope(eventType string, scope Scope, tenantID uuid.UUID) error {
	if strings.TrimSpace(eventType) == "" {
		return fmt.Errorf("%w: event type is required", ErrInvalidEvent)
	}
	return validateScopeAndTenant(scope, tenantID, eventType)
}

func validateScopeAndTenant(scope Scope, tenantID uuid.UUID, eventType string) error {
	switch scope {
	case ScopeTenant:
		if tenantID == uuid.Nil() {
			return fmt.Errorf("%w: tenant-scoped event %q requires non-nil tenant_id", ErrInvalidScope, eventType)
		}
		return nil
	case ScopeGlobal:
		if tenantID != uuid.Nil() {
			return fmt.Errorf("%w: global event %q cannot carry a non-nil tenant_id", ErrInvalidScope, eventType)
		}
		return nil
	case ScopeUnspecified:
		return fmt.Errorf("%w: event %q requires explicit ScopeTenant or ScopeGlobal", ErrInvalidScope, eventType)
	default:
		return fmt.Errorf("%w: event %q has unsupported scope %d", ErrInvalidScope, eventType, scope)
	}
}

func validateSchemaName(schema string) (string, error) {
	trimmed := strings.TrimSpace(schema)
	if trimmed == "" {
		return defaultInboxSchema, nil
	}
	if !pgIdentifierRegex.MatchString(trimmed) {
		return "", fmt.Errorf("events: invalid PostgreSQL inbox schema identifier %q", schema)
	}
	return trimmed, nil
}

func prepareEnvelope(ctx context.Context, evt Envelope, nowFn func() time.Time) Envelope {
	evt.Source = strings.TrimSpace(evt.Source)
	evt.Type = strings.TrimSpace(evt.Type)
	evt.Subject = strings.TrimSpace(evt.Subject)
	if evt.ID == uuid.Nil() {
		evt.ID = uuid.NewV7()
	}
	if evt.Time.IsZero() {
		if nowFn != nil {
			evt.Time = nowFn().UTC()
		} else {
			evt.Time = time.Now().UTC()
		}
	} else {
		evt.Time = evt.Time.UTC()
	}
	evt.TraceParent = CaptureTraceParent(ctx, evt.TraceParent)
	evt.TraceState = CaptureTraceState(ctx, evt.TraceState)
	evt.RequestID = captureRequestID(ctx, evt.RequestID)
	return evt
}

func captureRequestID(ctx context.Context, explicit string) string {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return trimmed
	}
	return strings.TrimSpace(telemetry.RequestIDFromContext(ctx))
}

func compactJSONPayload(raw jsontext.Value) ([]byte, error) {
	if len(raw) == 0 {
		return slices.Clone(raw), nil
	}
	cloned := slices.Clone(raw)
	if err := cloned.Compact(); err != nil {
		return nil, err
	}
	return []byte(cloned), nil
}
