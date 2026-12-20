package events

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

const (
	metricSubscriberDuration = "events.subscriber.duration"
	metricInboxOutcomes      = "events.inbox.outcomes"
	metricUnitSeconds        = "s"
	attrConsumer             = "consumer"
	attrOutcome              = "outcome"
	attrSpanConsumer         = "events.consumer"
	attrSpanEventType        = "events.type"
	attrSpanEventID          = "events.id"
	attrSpanEventSource      = "events.source"
	attrSpanOutcome          = "events.outcome"
	outcomeProcessed         = "processed"
	outcomeDeduplicated      = "deduplicated"
	outcomeFailed            = "failed"
	inboxTableName           = "sys_event_inbox"
	inboxClaimTimeout        = 5 * time.Second
)

// Supported sealed subscriber handler modes.
const (
	// HandlerModeUnspecified indicates no Handler was configured on a Subscriber.
	HandlerModeUnspecified HandlerMode = iota
	// HandlerModeTx executes inside a tenant-scoped ACID transaction paired with sys_event_inbox claim.
	HandlerModeTx
	// HandlerModeGlobalTx executes inside a global ACID transaction paired with sys_event_inbox claim.
	HandlerModeGlobalTx
	// HandlerModeEffect executes non-transactional side effects guarded by sys_event_inbox checks and recording.
	HandlerModeEffect
)

// Sentinel errors returned during domain event subscriber delivery.
var (
	// ErrSubscriberNotFound indicates no subscriber is registered for the given consumer and event type.
	// It is intentionally retryable so rolling upgrades tolerate transient N / N+1 subscriber skew.
	ErrSubscriberNotFound = errors.New("events: subscriber not registered for event type")
)

// HandlerMode classifies the sealed execution mode of a Subscriber's Handler.
type HandlerMode uint8

// StoredEvent represents an immutable CloudEvents v1.0 delivery envelope.
type StoredEvent struct {
	// ID uniquely identifies the published domain event.
	ID uuid.UUID
	// Source identifies the producing domain or module.
	Source string
	// Type is the versioned CloudEvents event type.
	Type string
	// Scope explicitly classifies the event as tenant-scoped or global.
	Scope Scope
	// TenantID scopes the event to a tenant when Scope is ScopeTenant, or uuid.Nil() for ScopeGlobal.
	TenantID uuid.UUID
	// Subject identifies the primary entity within the event source.
	Subject string
	// OccurredAt is the UTC timestamp when the event occurred.
	OccurredAt time.Time
	// TraceParent carries the W3C traceparent context for span linking.
	TraceParent string
	// TraceState carries the optional W3C tracestate context for distributed trace propagation.
	TraceState string
	// RequestID carries the originating req_ request correlation identifier.
	RequestID string
	// Payload holds the raw JSON-encoded thin event data (bounded by MaxPayloadBytes).
	Payload []byte
}

// Handler is the sealed sum type defining how a Subscriber executes against sys_event_inbox.
// Construct values exclusively via TxHandler, GlobalTxHandler, or EffectHandler.
type Handler interface {
	isEventHandler()
}

type txHandler func(ctx context.Context, tx db.Tx, evt StoredEvent) error

type globalTxHandler func(ctx context.Context, tx db.GlobalTx, evt StoredEvent) error

type effectHandler func(ctx context.Context, evt StoredEvent) error

// Subscriber binds a named idempotent consumer to one or more versioned domain event types.
type Subscriber struct {
	// Name uniquely identifies the idempotent consumer in sys_event_inbox.
	Name string
	// EventTypes lists the versioned CloudEvents types consumed by this subscriber.
	EventTypes []string
	// Handler defines the sealed execution mode (TxHandler, GlobalTxHandler, or EffectHandler).
	Handler Handler
	// Timeout optionally overrides the per-delivery execution timeout when positive.
	Timeout time.Duration
	// MaxAttempts optionally overrides the delivery retry budget when positive.
	MaxAttempts int
}

// SubscriberRegistryOption customizes SubscriberRegistry telemetry providers and PostgreSQL inbox schema.
type SubscriberRegistryOption func(*SubscriberRegistry)

// DispatchOption customizes OpenTelemetry providers and PostgreSQL inbox schema used by DispatchSubscriber.
type DispatchOption func(*dispatchConfig)

type dispatchConfig struct {
	meterProvider  metric.MeterProvider
	tracerProvider trace.TracerProvider
	inboxSchema    string
}

type subscriberTelemetry struct {
	tracer        trace.Tracer
	durationHist  metric.Float64Histogram
	inboxOutcomes metric.Int64Counter
}

// SubscriberRegistry indexes domain event subscribers by event type and (Name, EventType) pair.
type SubscriberRegistry struct {
	mu          sync.RWMutex
	subscribers []Subscriber
	byType      map[string][]Subscriber
	byPair      map[string]Subscriber
	inboxSchema string
	telemetry   subscriberTelemetry
}

// Validate enforces CloudEvents identity, scope/tenant alignment, 4 KiB payload ceiling, and JSON syntax invariants.
func (e StoredEvent) Validate() error {
	if e.ID == uuid.Nil() {
		return fmt.Errorf("%w: non-nil event_id is required", ErrInvalidEvent)
	}
	if err := validateEventTypeAndScope(e.Type, e.Scope, e.TenantID); err != nil {
		return err
	}
	if len(e.Payload) > MaxPayloadBytes {
		return fmt.Errorf("%w (%s: %d > %d bytes)", ErrPayloadTooLarge, e.Type, len(e.Payload), MaxPayloadBytes)
	}
	if len(e.Payload) > 0 && !jsontext.Value(e.Payload).IsValid() {
		return fmt.Errorf("%w: payload for %q is not valid JSON", ErrInvalidEvent, e.Type)
	}
	return nil
}

func (txHandler) isEventHandler() {}

func (globalTxHandler) isEventHandler() {}

func (effectHandler) isEventHandler() {}

// TxHandler constructs a Handler executing tenant-scoped side effects inside the same local ACID
// transaction as sys_event_inbox deduplication. Returns nil when fn is nil.
func TxHandler(fn func(ctx context.Context, tx db.Tx, evt StoredEvent) error) Handler {
	if fn == nil {
		return nil
	}
	return txHandler(fn)
}

// GlobalTxHandler constructs a Handler executing global side effects inside the same local ACID
// transaction as sys_event_inbox deduplication. Returns nil when fn is nil.
func GlobalTxHandler(fn func(ctx context.Context, tx db.GlobalTx, evt StoredEvent) error) Handler {
	if fn == nil {
		return nil
	}
	return globalTxHandler(fn)
}

// EffectHandler constructs a Handler executing non-transactional external side effects guarded by
// sys_event_inbox pre-check and post-execution claim. Returns nil when fn is nil.
func EffectHandler(fn func(ctx context.Context, evt StoredEvent) error) Handler {
	if fn == nil {
		return nil
	}
	return effectHandler(fn)
}

// String returns a human-readable label for m.
func (m HandlerMode) String() string {
	switch m {
	case HandlerModeTx:
		return "tx"
	case HandlerModeGlobalTx:
		return "global_tx"
	case HandlerModeEffect:
		return "effect"
	case HandlerModeUnspecified:
		return "unspecified"
	default:
		return "unspecified"
	}
}

// Mode returns the sealed HandlerMode configured on s.
func (s Subscriber) Mode() HandlerMode {
	switch s.Handler.(type) {
	case txHandler:
		return HandlerModeTx
	case globalTxHandler:
		return HandlerModeGlobalTx
	case effectHandler:
		return HandlerModeEffect
	default:
		return HandlerModeUnspecified
	}
}

// InvokeTx directly invokes a TxHandler subscriber inside a caller-managed db.Tx.
// Production deliveries always execute via DispatchSubscriber or DeliverWorker to enforce sys_event_inbox idempotency.
func (s Subscriber) InvokeTx(ctx context.Context, tx db.Tx, evt StoredEvent) error {
	fn, ok := s.Handler.(txHandler)
	if !ok {
		return fmt.Errorf("events: subscriber %q handler mode is %s, not tx", s.Name, s.Mode())
	}
	return fn(ctx, tx, evt)
}

// InvokeGlobalTx directly invokes a GlobalTxHandler subscriber inside a caller-managed db.GlobalTx.
// Production deliveries always execute via DispatchSubscriber or DeliverWorker to enforce sys_event_inbox idempotency.
func (s Subscriber) InvokeGlobalTx(ctx context.Context, tx db.GlobalTx, evt StoredEvent) error {
	fn, ok := s.Handler.(globalTxHandler)
	if !ok {
		return fmt.Errorf("events: subscriber %q handler mode is %s, not global_tx", s.Name, s.Mode())
	}
	return fn(ctx, tx, evt)
}

// InvokeEffect directly invokes an EffectHandler subscriber outside any DB transaction.
// Production deliveries always execute via DispatchSubscriber or DeliverWorker to enforce sys_event_inbox idempotency.
func (s Subscriber) InvokeEffect(ctx context.Context, evt StoredEvent) error {
	fn, ok := s.Handler.(effectHandler)
	if !ok {
		return fmt.Errorf("events: subscriber %q handler mode is %s, not effect", s.Name, s.Mode())
	}
	return fn(ctx, evt)
}

// WithSubscriberMeterProvider overrides the OTel MeterProvider used by SubscriberRegistry delivery.
func WithSubscriberMeterProvider(mp metric.MeterProvider) SubscriberRegistryOption {
	return func(r *SubscriberRegistry) {
		if mp != nil {
			r.telemetry = newSubscriberTelemetry(mp, nil, r.telemetry)
		}
	}
}

// WithSubscriberTracerProvider overrides the OTel TracerProvider used by SubscriberRegistry delivery.
func WithSubscriberTracerProvider(tp trace.TracerProvider) SubscriberRegistryOption {
	return func(r *SubscriberRegistry) {
		if tp != nil {
			r.telemetry = newSubscriberTelemetry(nil, tp, r.telemetry)
		}
	}
}

// WithInboxSchema configures the PostgreSQL schema containing sys_event_inbox for SubscriberRegistry
// (defaults to "public" when empty). Panics on invalid SQL identifiers during startup construction.
func WithInboxSchema(schema string) SubscriberRegistryOption {
	validated, err := validateSchemaName(schema)
	if err != nil {
		panic(err.Error())
	}
	return func(r *SubscriberRegistry) {
		r.inboxSchema = validated
	}
}

// WithDispatchMeterProvider overrides the OTel MeterProvider used by DispatchSubscriber.
func WithDispatchMeterProvider(mp metric.MeterProvider) DispatchOption {
	return func(cfg *dispatchConfig) {
		if mp != nil {
			cfg.meterProvider = mp
		}
	}
}

// WithDispatchTracerProvider overrides the OTel TracerProvider used by DispatchSubscriber.
func WithDispatchTracerProvider(tp trace.TracerProvider) DispatchOption {
	return func(cfg *dispatchConfig) {
		if tp != nil {
			cfg.tracerProvider = tp
		}
	}
}

// WithDispatchInboxSchema overrides the PostgreSQL schema containing sys_event_inbox for DispatchSubscriber.
func WithDispatchInboxSchema(schema string) DispatchOption {
	return func(cfg *dispatchConfig) {
		cfg.inboxSchema = schema
	}
}

// NewSubscriberRegistry constructs an empty SubscriberRegistry targeting the "public" inbox schema by default.
func NewSubscriberRegistry(opts ...SubscriberRegistryOption) *SubscriberRegistry {
	reg := &SubscriberRegistry{
		byType:      make(map[string][]Subscriber),
		byPair:      make(map[string]Subscriber),
		inboxSchema: defaultInboxSchema,
		telemetry:   newSubscriberTelemetry(otel.GetMeterProvider(), otel.GetTracerProvider(), subscriberTelemetry{}),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(reg)
		}
	}
	return reg
}

// InboxSchema returns the validated PostgreSQL schema name targeted by r for sys_event_inbox queries.
func (r *SubscriberRegistry) InboxSchema() string {
	if r == nil || r.inboxSchema == "" {
		return defaultInboxSchema
	}
	return r.inboxSchema
}

// DispatchSubscriber executes sub at most once per (sub.Name, evt.ID) via sys_event_inbox:
//   - TxHandler claims sys_event_inbox and executes inside a single ACID WithinTenantTx.
//   - GlobalTxHandler claims sys_event_inbox and executes inside a single ACID WithinGlobalTx.
//   - EffectHandler checks sys_event_inbox before executing outside any DB tx, then records sys_event_inbox.
func DispatchSubscriber(
	ctx context.Context,
	transactor db.Transactor,
	sub Subscriber,
	evt StoredEvent,
	opts ...DispatchOption,
) (bool, error) {
	cfg := dispatchConfig{inboxSchema: defaultInboxSchema}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	schema, err := validateSchemaName(cfg.inboxSchema)
	if err != nil {
		return false, err
	}
	mp := cfg.meterProvider
	if mp == nil {
		mp = otel.GetMeterProvider()
	}
	tp := cfg.tracerProvider
	if tp == nil {
		tp = otel.GetTracerProvider()
	}
	tel := newSubscriberTelemetry(mp, tp, subscriberTelemetry{})
	return dispatchSubscriberWithTelemetry(ctx, transactor, sub, evt, tel, schema)
}

func dispatchSubscriberWithTelemetry(
	ctx context.Context,
	transactor db.Transactor,
	sub Subscriber,
	evt StoredEvent,
	tel subscriberTelemetry,
	inboxSchema string,
) (bool, error) {
	if transactor == nil {
		return false, errors.New("events: Transactor is required to dispatch subscriber")
	}
	name := strings.TrimSpace(sub.Name)
	if name == "" || sub.Mode() == HandlerModeUnspecified {
		return false, errors.New("events: valid Subscriber Name and sealed Handler are required")
	}
	if err := evt.Validate(); err != nil {
		return false, Terminal(err)
	}

	if evt.RequestID != "" && telemetry.RequestIDFromContext(ctx) == "" {
		ctx = telemetry.WithRequestID(ctx, evt.RequestID)
	}
	spanAttrs := []attribute.KeyValue{
		attribute.String(attrSpanConsumer, name),
		attribute.String(attrSpanEventType, evt.Type),
		attribute.String(attrSpanEventID, evt.ID.String()),
		attribute.String(attrSpanEventSource, evt.Source),
	}
	if reqID := telemetry.RequestIDFromContext(ctx); reqID != "" {
		spanAttrs = append(spanAttrs, attribute.String(telemetry.AttrRequestID, reqID))
	}
	spanCtx, span := tel.tracer.Start(
		ctx,
		"events.consume/"+name,
		trace.WithAttributes(spanAttrs...),
	)
	defer span.End()

	telemetry.SetDiagnosticTags(spanCtx, map[string]string{
		attrSpanConsumer:  name,
		attrSpanEventType: evt.Type,
		attrSpanEventID:   evt.ID.String(),
	})

	start := time.Now()
	executed, err := dispatchByHandlerMode(spanCtx, transactor, name, sub, evt, inboxSchema)
	outcome := classifyInboxOutcome(executed, err)
	span.SetAttributes(attribute.String(attrSpanOutcome, outcome))
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	tel.recordOutcome(spanCtx, name, evt.Type, outcome, time.Since(start).Seconds())
	return executed, err
}

func dispatchByHandlerMode(
	ctx context.Context,
	transactor db.Transactor,
	name string,
	sub Subscriber,
	evt StoredEvent,
	inboxSchema string,
) (bool, error) {
	switch h := sub.Handler.(type) {
	case txHandler:
		if evt.Scope != ScopeTenant || evt.TenantID == uuid.Nil() {
			return false, Terminal(fmt.Errorf("%w: subscriber %q requires ScopeTenant with non-nil TenantID for TxHandler", ErrInvalidScope, name))
		}
		return dispatchSubscriberTx(ctx, transactor, inboxSchema, name, h, evt)
	case globalTxHandler:
		if evt.Scope != ScopeGlobal || evt.TenantID != uuid.Nil() {
			return false, Terminal(fmt.Errorf("%w: subscriber %q GlobalTxHandler cannot process non-global event %s", ErrInvalidScope, name, evt.ID))
		}
		return dispatchSubscriberGlobalTx(ctx, transactor, inboxSchema, name, h, evt)
	case effectHandler:
		return dispatchSubscriberEffect(ctx, transactor, inboxSchema, name, h, evt)
	default:
		return false, Terminal(fmt.Errorf("events: subscriber %q has unsupported handler mode", name))
	}
}

func classifyInboxOutcome(executed bool, err error) string {
	if err != nil {
		return outcomeFailed
	}
	if executed {
		return outcomeProcessed
	}
	return outcomeDeduplicated
}

// DeliverSubscriberEvent resolves the targeted Subscriber and dispatches args idempotently via sys_event_inbox.
func DeliverSubscriberEvent(
	ctx context.Context,
	transactor db.Transactor,
	reg *SubscriberRegistry,
	args DeliverEventJobArgs,
) (bool, error) {
	telemetry.SetDiagnosticTags(ctx, map[string]string{
		attrSpanConsumer:  strings.TrimSpace(args.ConsumerName),
		attrSpanEventType: args.EventType,
		attrSpanEventID:   args.EventID.String(),
	})
	if transactor == nil {
		return false, errors.New("events: Transactor is required to deliver subscriber event")
	}
	if args.EventID == uuid.Nil() {
		return false, Terminal(fmt.Errorf("%w: non-nil event_id is required", ErrInvalidEvent))
	}
	if reg == nil {
		return false, ErrSubscriberNotFound
	}
	sub, ok := reg.Lookup(args.ConsumerName, args.EventType)
	if !ok {
		return false, fmt.Errorf("%w: (%q, %q)", ErrSubscriberNotFound, args.ConsumerName, args.EventType)
	}

	evt, err := storedEventFromDeliverArgs(ctx, args)
	if err != nil {
		return false, Terminal(err)
	}
	return dispatchSubscriberWithTelemetry(ctx, transactor, sub, evt, reg.telemetry, reg.InboxSchema())
}

// Register validates and registers sub, panicking on blank consumer names, nil handlers,
// negative timeouts or retry counts, empty event type lists, or duplicate (Name, EventType) pairs.
func (r *SubscriberRegistry) Register(sub Subscriber) {
	name := strings.TrimSpace(sub.Name)
	if name == "" {
		panic("events: subscriber Name must not be empty")
	}
	if sub.Mode() == HandlerModeUnspecified {
		panic(fmt.Sprintf("events: subscriber %q must set a non-nil Handler via TxHandler, GlobalTxHandler, or EffectHandler", name))
	}
	if sub.Timeout < 0 {
		panic(fmt.Sprintf("events: subscriber %q Timeout must not be negative", name))
	}
	if sub.MaxAttempts < 0 {
		panic(fmt.Sprintf("events: subscriber %q MaxAttempts must not be negative", name))
	}
	if len(sub.EventTypes) == 0 {
		panic(fmt.Sprintf("events: subscriber %q must declare at least one EventType", name))
	}

	normalizedTypes := make([]string, 0, len(sub.EventTypes))
	for _, et := range sub.EventTypes {
		trimmed := strings.TrimSpace(et)
		if trimmed == "" {
			panic(fmt.Sprintf("events: subscriber %q contains empty EventType", name))
		}
		normalizedTypes = append(normalizedTypes, trimmed)
	}

	cleanSub := Subscriber{
		Name:        name,
		EventTypes:  normalizedTypes,
		Handler:     sub.Handler,
		Timeout:     sub.Timeout,
		MaxAttempts: sub.MaxAttempts,
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	for _, et := range normalizedTypes {
		pairKey := subscriberPairKey(name, et)
		if _, dup := r.byPair[pairKey]; dup {
			panic(fmt.Sprintf("events: duplicate subscriber registration (%q, %q)", name, et))
		}
	}

	r.subscribers = append(r.subscribers, cleanSub)
	for _, et := range normalizedTypes {
		pairKey := subscriberPairKey(name, et)
		r.byPair[pairKey] = cleanSub
		r.byType[et] = append(r.byType[et], cleanSub)
	}
}

// Lookup resolves a single registered Subscriber by (name, eventType) in O(1).
func (r *SubscriberRegistry) Lookup(name, eventType string) (Subscriber, bool) {
	if r == nil {
		return Subscriber{}, false
	}
	pairKey := subscriberPairKey(strings.TrimSpace(name), strings.TrimSpace(eventType))
	r.mu.RLock()
	sub, ok := r.byPair[pairKey]
	r.mu.RUnlock()
	return sub, ok
}

// SubscribersFor returns a snapshot of registered subscribers for eventType in registration order.
func (r *SubscriberRegistry) SubscribersFor(eventType string) []Subscriber {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.Clone(r.byType[strings.TrimSpace(eventType)])
}

// Count returns the total number of registered Subscriber definitions.
func (r *SubscriberRegistry) Count() int {
	if r == nil {
		return 0
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.subscribers)
}

func (r *SubscriberRegistry) maxTimeout(txOnly bool) time.Duration {
	if r == nil {
		return 0
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	var maxDur time.Duration
	for _, sub := range r.subscribers {
		if txOnly && sub.Mode() == HandlerModeEffect {
			continue
		}
		if sub.Timeout > maxDur {
			maxDur = sub.Timeout
		}
	}
	return maxDur
}

func subscriberPairKey(name, eventType string) string {
	return name + "\x00" + eventType
}

func storedEventFromDeliverArgs(ctx context.Context, args DeliverEventJobArgs) (StoredEvent, error) {
	payload, err := compactJSONPayload(args.Payload)
	if err != nil {
		return StoredEvent{}, fmt.Errorf("%w: payload for %q is not valid JSON: %w", ErrInvalidEvent, args.EventType, err)
	}
	return StoredEvent{
		ID:          args.EventID,
		Source:      args.Source,
		Type:        args.EventType,
		Scope:       args.Scope,
		TenantID:    args.TenantID,
		Subject:     args.Subject,
		OccurredAt:  args.OccurredAt,
		TraceParent: strings.TrimSpace(args.TraceParent),
		TraceState:  strings.TrimSpace(args.TraceState),
		RequestID:   captureRequestID(ctx, args.RequestID),
		Payload:     payload,
	}, nil
}

func storedEventFromOutboxArgs(ctx context.Context, args OutboxEventJobArgs) (StoredEvent, error) {
	payload, err := compactJSONPayload(args.Payload)
	if err != nil {
		return StoredEvent{}, fmt.Errorf("%w: payload for %q is not valid JSON: %w", ErrInvalidEvent, args.EventType, err)
	}
	return StoredEvent{
		ID:          args.EventID,
		Source:      args.Source,
		Type:        args.EventType,
		Scope:       args.Scope,
		TenantID:    args.TenantID,
		Subject:     args.Subject,
		OccurredAt:  args.OccurredAt,
		TraceParent: strings.TrimSpace(args.TraceParent),
		TraceState:  strings.TrimSpace(args.TraceState),
		RequestID:   captureRequestID(ctx, args.RequestID),
		Payload:     payload,
	}, nil
}

func storedEventFromPeerArgs(ctx context.Context, args PeerDeliverJobArgs) (StoredEvent, error) {
	payload, err := compactJSONPayload(args.Payload)
	if err != nil {
		return StoredEvent{}, fmt.Errorf("%w: payload for %q is not valid JSON: %w", ErrInvalidEvent, args.EventType, err)
	}
	return StoredEvent{
		ID:          args.EventID,
		Source:      args.Source,
		Type:        args.EventType,
		Scope:       args.Scope,
		TenantID:    args.TenantID,
		Subject:     args.Subject,
		OccurredAt:  args.OccurredAt,
		TraceParent: strings.TrimSpace(args.TraceParent),
		TraceState:  strings.TrimSpace(args.TraceState),
		RequestID:   captureRequestID(ctx, args.RequestID),
		Payload:     payload,
	}, nil
}

func inboxTableRef(schema string) string {
	return pgx.Identifier{schema, inboxTableName}.Sanitize()
}

func claimEventInbox(ctx context.Context, dbtx raw.DBTX, schema, name string, eventID uuid.UUID) (bool, error) {
	query := fmt.Sprintf(
		`INSERT INTO %s (consumer_name, event_id)
		 VALUES ($1, $2)
		 ON CONFLICT (consumer_name, event_id) DO NOTHING`,
		inboxTableRef(schema),
	)
	tag, execErr := dbtx.Exec(ctx, query, name, eventID)
	if execErr != nil {
		return false, fmt.Errorf("events: claim sys_event_inbox (%s, %s): %w", name, eventID, execErr)
	}
	return tag.RowsAffected() > 0, nil
}

func dispatchSubscriberTx(
	ctx context.Context,
	transactor db.TenantTransactor,
	inboxSchema, name string,
	handleTx func(ctx context.Context, tx db.Tx, evt StoredEvent) error,
	evt StoredEvent,
) (bool, error) {
	executed := false
	err := transactor.WithinTenantTx(ctx, evt.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		claimed, claimErr := claimEventInbox(txCtx, raw.UnwrapTx(tx), inboxSchema, name, evt.ID)
		if claimErr != nil || !claimed {
			executed = false
			return claimErr
		}
		if handleErr := handleTx(txCtx, tx, evt); handleErr != nil {
			return fmt.Errorf("events: subscriber %q failed on %s (%s): %w", name, evt.Type, evt.ID, handleErr)
		}
		executed = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return executed, nil
}

func dispatchSubscriberGlobalTx(
	ctx context.Context,
	transactor db.GlobalTransactor,
	inboxSchema, name string,
	handleGlobalTx func(ctx context.Context, tx db.GlobalTx, evt StoredEvent) error,
	evt StoredEvent,
) (bool, error) {
	executed := false
	err := transactor.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		claimed, claimErr := claimEventInbox(txCtx, raw.UnwrapGlobalTx(tx), inboxSchema, name, evt.ID)
		if claimErr != nil || !claimed {
			executed = false
			return claimErr
		}
		if handleErr := handleGlobalTx(txCtx, tx, evt); handleErr != nil {
			return fmt.Errorf("events: global subscriber %q failed on %s (%s): %w", name, evt.Type, evt.ID, handleErr)
		}
		executed = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return executed, nil
}

func dispatchSubscriberEffect(
	ctx context.Context,
	transactor db.Transactor,
	inboxSchema, name string,
	handleEffect func(ctx context.Context, evt StoredEvent) error,
	evt StoredEvent,
) (bool, error) {
	alreadyProcessed, err := isInboxClaimed(ctx, transactor, inboxSchema, name, evt)
	if err != nil || alreadyProcessed {
		return false, err
	}
	if effectErr := handleEffect(ctx, evt); effectErr != nil {
		return false, fmt.Errorf("events: subscriber %q effect failed on %s (%s): %w", name, evt.Type, evt.ID, effectErr)
	}
	// Detach from late job-deadline cancellation so a succeeded external effect still records its inbox claim.
	claimCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), inboxClaimTimeout)
	defer cancel()
	if err := recordInboxClaim(claimCtx, transactor, inboxSchema, name, evt); err != nil {
		return false, err
	}
	return true, nil
}

func isInboxClaimed(ctx context.Context, transactor db.Transactor, inboxSchema, name string, evt StoredEvent) (bool, error) {
	query := fmt.Sprintf(
		`SELECT 1 FROM %s WHERE consumer_name = $1 AND event_id = $2`,
		inboxTableRef(inboxSchema),
	)
	checkInbox := func(txCtx context.Context, dbtx raw.DBTX) (bool, error) {
		var marker int
		scanErr := dbtx.QueryRow(txCtx, query, name, evt.ID).Scan(&marker)
		if scanErr != nil {
			if errors.Is(scanErr, pgx.ErrNoRows) {
				return false, nil
			}
			return false, fmt.Errorf("events: check sys_event_inbox (%s, %s): %w", name, evt.ID, scanErr)
		}
		return true, nil
	}

	var alreadyProcessed bool
	if evt.Scope == ScopeGlobal {
		err := transactor.WithinGlobalRead(ctx, nil, func(txCtx context.Context, r db.GlobalReader) error {
			var checkErr error
			alreadyProcessed, checkErr = checkInbox(txCtx, raw.UnwrapGlobalReader(r))
			return checkErr
		})
		return alreadyProcessed, err
	}
	err := transactor.WithinTenantRead(ctx, evt.TenantID, func(txCtx context.Context, r db.Reader) error {
		var checkErr error
		alreadyProcessed, checkErr = checkInbox(txCtx, raw.UnwrapReader(r))
		return checkErr
	})
	return alreadyProcessed, err
}

func recordInboxClaim(ctx context.Context, transactor db.Transactor, inboxSchema, name string, evt StoredEvent) error {
	if evt.Scope == ScopeGlobal {
		return transactor.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
			_, recErr := claimEventInbox(txCtx, raw.UnwrapGlobalTx(tx), inboxSchema, name, evt.ID)
			return recErr
		})
	}
	return transactor.WithinTenantTx(ctx, evt.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		_, recErr := claimEventInbox(txCtx, raw.UnwrapTx(tx), inboxSchema, name, evt.ID)
		return recErr
	})
}

func newSubscriberTelemetry(mp metric.MeterProvider, tp trace.TracerProvider, base subscriberTelemetry) subscriberTelemetry {
	out := base
	if tp != nil {
		out.tracer = tp.Tracer(eventsScopeName)
	}
	if mp != nil {
		meter := mp.Meter(eventsScopeName)
		if h, err := meter.Float64Histogram(
			metricSubscriberDuration,
			metric.WithUnit(metricUnitSeconds),
			metric.WithDescription("Duration of domain event subscriber execution in seconds."),
		); err != nil {
			otel.Handle(fmt.Errorf("events: create subscriber duration histogram: %w", err))
		} else {
			out.durationHist = h
		}
		if c, err := meter.Int64Counter(
			metricInboxOutcomes,
			metric.WithUnit(metricUnitEvent),
			metric.WithDescription("Count of domain event inbox delivery outcomes."),
		); err != nil {
			otel.Handle(fmt.Errorf("events: create inbox outcomes counter: %w", err))
		} else {
			out.inboxOutcomes = c
		}
	}
	return out
}

func (t subscriberTelemetry) recordOutcome(ctx context.Context, consumer, eventType, outcome string, durSeconds float64) {
	if ctx == nil {
		return
	}
	opt := metric.WithAttributes(
		attribute.String(attrConsumer, consumer),
		attribute.String(attrEventType, eventType),
		attribute.String(attrOutcome, outcome),
	)
	if t.durationHist != nil {
		t.durationHist.Record(ctx, durSeconds, opt)
	}
	if t.inboxOutcomes != nil {
		t.inboxOutcomes.Add(ctx, 1, opt)
	}
}
