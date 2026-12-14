// Package events provides CloudEvents v1.0 transactional domain event publishing and direct in-tx 1-to-N subscriber delivery over River + sys_event_inbox.
package events

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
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
	// DefaultQueue is the default River queue for per-subscriber domain event delivery jobs.
	DefaultQueue = "domain_events"
	// MaxPayloadBytes enforces the Thin Event JSON payload ceiling (4 KiB) embedded in DeliverEventJobArgs.
	// Payloads exceeding this ceiling fail fast at publish time instead of bloating public.river_job.
	MaxPayloadBytes = 4096
	// DeliverEventJobKind is the canonical River job kind identifier for per-subscriber domain event delivery.
	DeliverEventJobKind = "kernel.domain_event_deliver"

	eventsScopeName       = "github.com/felinics/memoh/v2/server/kernel/events"
	metricEventsPublished = "events.published"
	metricUnitEvent       = "{event}"
	attrEventSource       = "source"
	attrEventType         = "event_type"
	traceParentHeader     = "traceparent"
)

var (
	_ jobs.ScopedJobArgs = DeliverEventJobArgs{}

	// ErrPublisherNotConfigured indicates TxPublisher was constructed without a jobs.Enqueuer or SubscriberRegistry.
	ErrPublisherNotConfigured = errors.New("events: publisher requires non-nil enqueuer and subscriber registry")
	// ErrPayloadTooLarge indicates the serialized domain event payload exceeds MaxPayloadBytes.
	ErrPayloadTooLarge = errors.New("events: payload exceeds max thin event size")
)

// Envelope represents a CloudEvents v1.0 domain event published atomically inside a DB transaction.
type Envelope struct {
	// ID uniquely identifies the event; zero generates a UUIDv7.
	ID uuid.UUID
	// Source identifies the producing domain or module.
	Source string
	// Type is the versioned CloudEvents event type (e.g. "iam.team.created.v1").
	Type string
	// TeamID scopes the event to a tenant team, or uuid.Nil() for global events.
	TeamID uuid.UUID
	// Subject identifies the primary entity within the event source.
	Subject string
	// Time records when the event occurred (defaults to current UTC time).
	Time time.Time
	// TraceParent carries the W3C traceparent context for asynchronous span linking.
	TraceParent string
	// RequestID carries the originating req_ request correlation identifier.
	RequestID string
	// Data holds the JSON-serializable thin event payload (must stay within MaxPayloadBytes).
	Data any
}

// DeliverEventJobArgs is the per-subscriber River delivery job enqueued atomically in the publishing transaction.
type DeliverEventJobArgs struct {
	// ConsumerName identifies the target registered subscriber.
	ConsumerName string `json:"consumer_name"`
	// EventID uniquely identifies the published CloudEvent for sys_event_inbox deduplication.
	EventID uuid.UUID `json:"event_id"`
	// Source identifies the producing domain or module.
	Source string `json:"source,omitzero"`
	// EventType is the versioned CloudEvents event type.
	EventType string `json:"event_type"`
	// TeamID scopes the delivery to a tenant team, or uuid.Nil() for global events.
	TeamID uuid.UUID `json:"team_id"`
	// Subject identifies the primary entity within the event source.
	Subject string `json:"subject,omitzero"`
	// OccurredAt is the UTC timestamp of the original domain event.
	OccurredAt time.Time `json:"occurred_at"`
	// TraceParent carries the original publisher W3C traceparent for asynchronous span linking.
	TraceParent string `json:"traceparent,omitzero"`
	// RequestID carries the originating req_ request correlation identifier.
	RequestID string `json:"request_id,omitzero"`
	// Payload carries the thin zero-PII JSON event bytes bounded by MaxPayloadBytes.
	Payload jsontext.Value `json:"payload,omitempty" jobs:"opaque" reason:"zero-PII thin CloudEvent payload bounded to 4 KiB"`
}

// Publisher enqueues matching domain event deliveries atomically inside the caller's opaque db.Tx.
type Publisher interface {
	// PublishTx validates evt and enqueues matching subscriber deliveries inside tx.
	PublishTx(ctx context.Context, tx db.Tx, evt Envelope) error
}

// GlobalPublisher enqueues non-team-scoped domain event deliveries atomically inside the caller's opaque db.GlobalTx.
type GlobalPublisher interface {
	// PublishGlobalTx validates a non-team-scoped evt and enqueues matching subscriber deliveries inside tx.
	PublishGlobalTx(ctx context.Context, tx db.GlobalTx, evt Envelope) error
}

// PublisherOption customizes TxPublisher construction.
type PublisherOption func(*TxPublisher)

// TxPublisher uses River's transactional queue directly as the outbox, batch-enqueuing DeliverEventJobArgs
// for matching subscribers on the caller's active database transaction (zero DB writes when no subscriber matches).
type TxPublisher struct {
	enqueuer         jobs.Enqueuer
	subscribers      *SubscriberRegistry
	meterProvider    metric.MeterProvider
	publishedCounter metric.Int64Counter
	now              func() time.Time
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

// NewTxPublisher constructs a transactional Publisher backed directly by River's transactional outbox.
func NewTxPublisher(enqueuer jobs.Enqueuer, subscribers *SubscriberRegistry, opts ...PublisherOption) *TxPublisher {
	p := &TxPublisher{
		enqueuer:    enqueuer,
		subscribers: subscribers,
		now:         func() time.Time { return time.Now().UTC() },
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

// Kind returns the canonical River job kind identifier for per-subscriber domain event delivery.
func (DeliverEventJobArgs) Kind() string { return DeliverEventJobKind }

// InsertPolicy declares the canonical River queue and attempt budget for domain event deliveries.
func (DeliverEventJobArgs) InsertPolicy() jobs.InsertOpts {
	return jobs.InsertOpts{
		Queue:       DefaultQueue,
		MaxAttempts: DefaultDeliverMaxAttempts,
	}
}

// LogScope exposes the non-zero tenant team identifier for worker trace attributes and structured logs.
func (a DeliverEventJobArgs) LogScope() (string, string) {
	if a.TeamID == uuid.Nil() {
		return "", ""
	}
	return a.TeamID.String(), ""
}

// PublishTx validates the team-scoped thin event and batch-enqueues per-subscriber delivery jobs
// in the same ACID transaction (zero DB writes when no subscribers match evt.Type).
func (p *TxPublisher) PublishTx(ctx context.Context, tx db.Tx, evt Envelope) error {
	if evt.TeamID == uuid.Nil() {
		return fmt.Errorf("events: missing team for %s", evt.Type)
	}
	prepared, items, err := p.prepareBatch(ctx, evt)
	if err != nil {
		return err
	}
	if len(items) > 0 {
		if _, err := p.enqueuer.InsertManyTx(ctx, tx, items); err != nil {
			return fmt.Errorf("events: enqueue deliveries (%s): %w", prepared.Type, err)
		}
	}
	p.recordPublished(ctx, prepared)
	return nil
}

// PublishGlobalTx validates the global thin event (team_id = uuid.Nil()) and batch-enqueues
// per-subscriber delivery jobs in the same ACID transaction (zero DB writes when no subscribers match evt.Type).
func (p *TxPublisher) PublishGlobalTx(ctx context.Context, tx db.GlobalTx, evt Envelope) error {
	if evt.TeamID != uuid.Nil() {
		return fmt.Errorf("events: global event %s cannot have a team", evt.Type)
	}
	prepared, items, err := p.prepareBatch(ctx, evt)
	if err != nil {
		return err
	}
	if len(items) > 0 {
		if _, err := p.enqueuer.InsertManyTx(ctx, tx, items); err != nil {
			return fmt.Errorf("events: enqueue global deliveries (%s): %w", prepared.Type, err)
		}
	}
	p.recordPublished(ctx, prepared)
	return nil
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

func (p *TxPublisher) prepareBatch(ctx context.Context, evt Envelope) (Envelope, []jobs.BatchItem, error) {
	if p == nil || p.enqueuer == nil || p.subscribers == nil {
		return evt, nil, ErrPublisherNotConfigured
	}
	evt = prepareEnvelope(ctx, evt, p.now)
	payload, err := json.Marshal(evt.Data)
	if err != nil {
		return evt, nil, fmt.Errorf("events: marshal payload (%s): %w", evt.Type, err)
	}
	if len(payload) > MaxPayloadBytes {
		return evt, nil, fmt.Errorf("%w (%s: %d > %d bytes)", ErrPayloadTooLarge, evt.Type, len(payload), MaxPayloadBytes)
	}

	subs := p.subscribers.SubscribersFor(evt.Type)
	if len(subs) == 0 {
		return evt, nil, nil
	}

	inlinePayload := jsontext.Value(payload)
	items := make([]jobs.BatchItem, len(subs))
	for i, sub := range subs {
		queue := strings.TrimSpace(sub.Queue)
		if queue == "" {
			queue = DefaultQueue
		}
		items[i] = jobs.BatchItem{
			Args: DeliverEventJobArgs{
				ConsumerName: sub.Name,
				EventID:      evt.ID,
				Source:       evt.Source,
				EventType:    evt.Type,
				TeamID:       evt.TeamID,
				Subject:      evt.Subject,
				OccurredAt:   evt.Time,
				TraceParent:  evt.TraceParent,
				RequestID:    evt.RequestID,
				Payload:      inlinePayload,
			},
			Opts: &jobs.InsertOpts{Queue: queue},
		}
	}
	return evt, items, nil
}

func prepareEnvelope(ctx context.Context, evt Envelope, nowFn func() time.Time) Envelope {
	if evt.ID == uuid.Nil() {
		evt.ID = uuid.NewV7()
	}
	if evt.Time.IsZero() {
		if nowFn != nil {
			evt.Time = nowFn().UTC()
		} else {
			evt.Time = time.Now().UTC()
		}
	}
	evt.TraceParent = CaptureTraceParent(ctx, evt.TraceParent)
	evt.RequestID = captureRequestID(ctx, evt.RequestID)
	return evt
}

func captureRequestID(ctx context.Context, explicit string) string {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return trimmed
	}
	return strings.TrimSpace(telemetry.RequestIDFromContext(ctx))
}
