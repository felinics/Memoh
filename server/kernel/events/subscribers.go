package events

import (
	"context"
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
	inboxClaimTimeout        = 5 * time.Second
)

// Sentinel errors returned during domain event subscriber delivery.
var (
	// ErrSubscriberNotFound indicates no subscriber is registered for the given consumer and event type.
	ErrSubscriberNotFound = errors.New("events: subscriber not registered for event type")
)

// StoredEvent represents an immutable CloudEvents delivery envelope decoded from DeliverEventJobArgs.
type StoredEvent struct {
	// ID uniquely identifies the published domain event.
	ID uuid.UUID
	// Source identifies the producing domain or module.
	Source string
	// Type is the versioned CloudEvents event type.
	Type string
	// TeamID scopes the event to a tenant team, or uuid.Nil() for global events.
	TeamID uuid.UUID
	// Subject identifies the primary entity within the event source.
	Subject string
	// OccurredAt is the UTC timestamp when the event occurred.
	OccurredAt time.Time
	// TraceParent carries the W3C traceparent context for span linking.
	TraceParent string
	// RequestID carries the originating req_ request correlation identifier.
	RequestID string
	// Payload holds the raw JSON-encoded event data.
	Payload []byte
}

// Subscriber binds a named idempotent consumer to one or more versioned domain event types.
// Exactly one of HandleTx (team-scoped ACID Inbox), HandleGlobalTx (global ACID Inbox),
// or HandleEffect (non-tx external side effect) must be set.
type Subscriber struct {
	// Name uniquely identifies the idempotent consumer in sys_event_inbox.
	Name string
	// EventTypes lists the versioned CloudEvents types consumed by this subscriber.
	EventTypes []string
	// Queue optionally overrides the River queue name (defaults to DefaultQueue).
	Queue string
	// HandleTx executes team-scoped side effects inside the same ACID transaction as inbox claim.
	HandleTx func(ctx context.Context, tx db.Tx, evt StoredEvent) error
	// HandleGlobalTx executes global side effects inside the same ACID transaction as inbox claim.
	HandleGlobalTx func(ctx context.Context, tx db.GlobalTx, evt StoredEvent) error
	// HandleEffect executes non-transactional external side effects guarded by sys_event_inbox.
	HandleEffect func(ctx context.Context, evt StoredEvent) error
}

// SubscriberRegistryOption customizes SubscriberRegistry telemetry providers.
type SubscriberRegistryOption func(*SubscriberRegistry)

// DispatchOption customizes OpenTelemetry providers used by DispatchSubscriber.
type DispatchOption func(*subscriberTelemetryConfig)

type subscriberTelemetryConfig struct {
	meterProvider  metric.MeterProvider
	tracerProvider trace.TracerProvider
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
	telemetry   subscriberTelemetry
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

// WithDispatchMeterProvider overrides the OTel MeterProvider used by DispatchSubscriber.
func WithDispatchMeterProvider(mp metric.MeterProvider) DispatchOption {
	return func(cfg *subscriberTelemetryConfig) {
		if mp != nil {
			cfg.meterProvider = mp
		}
	}
}

// WithDispatchTracerProvider overrides the OTel TracerProvider used by DispatchSubscriber.
func WithDispatchTracerProvider(tp trace.TracerProvider) DispatchOption {
	return func(cfg *subscriberTelemetryConfig) {
		if tp != nil {
			cfg.tracerProvider = tp
		}
	}
}

// NewSubscriberRegistry constructs an empty SubscriberRegistry.
func NewSubscriberRegistry(opts ...SubscriberRegistryOption) *SubscriberRegistry {
	reg := &SubscriberRegistry{
		byType:    make(map[string][]Subscriber),
		byPair:    make(map[string]Subscriber),
		telemetry: newSubscriberTelemetry(otel.GetMeterProvider(), otel.GetTracerProvider(), subscriberTelemetry{}),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(reg)
		}
	}
	return reg
}

// DispatchSubscriber executes sub at most once per (sub.Name, evt.ID) via sys_event_inbox:
//   - HandleTx claims sys_event_inbox and executes inside a single ACID WithinTeamTx.
//   - HandleGlobalTx claims sys_event_inbox and executes inside a single ACID WithinGlobalTx for global events.
//   - HandleEffect checks sys_event_inbox before executing outside any DB tx, then records sys_event_inbox.
func DispatchSubscriber(
	ctx context.Context,
	transactor db.Transactor,
	sub Subscriber,
	evt StoredEvent,
	opts ...DispatchOption,
) (bool, error) {
	var cfg subscriberTelemetryConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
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
	return dispatchSubscriberWithTelemetry(ctx, transactor, sub, evt, tel)
}

func dispatchSubscriberWithTelemetry(
	ctx context.Context,
	transactor db.Transactor,
	sub Subscriber,
	evt StoredEvent,
	tel subscriberTelemetry,
) (bool, error) {
	if transactor == nil {
		return false, errors.New("events: Transactor is required to dispatch subscriber")
	}
	name := strings.TrimSpace(sub.Name)
	setCount := subscriberHandlerCount(sub)
	if name == "" || setCount != 1 {
		return false, errors.New("events: valid Subscriber Name and exactly one of HandleTx, HandleGlobalTx, or HandleEffect are required")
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
	executed, err := dispatchByHandlerMode(spanCtx, transactor, name, sub, evt)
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
) (bool, error) {
	if sub.HandleTx != nil {
		if evt.TeamID == uuid.Nil() {
			return false, fmt.Errorf("events: subscriber %q requires non-nil TeamID for HandleTx", name)
		}
		return dispatchSubscriberTx(ctx, transactor, name, sub.HandleTx, evt)
	}
	if sub.HandleGlobalTx != nil {
		if evt.TeamID != uuid.Nil() {
			return false, fmt.Errorf("events: subscriber %q HandleGlobalTx cannot process team-scoped event %s", name, evt.ID)
		}
		return dispatchSubscriberGlobalTx(ctx, transactor, name, sub.HandleGlobalTx, evt)
	}
	return dispatchSubscriberEffect(ctx, transactor, name, sub.HandleEffect, evt)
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
		return false, errors.New("events: non-nil eventID is required")
	}
	if reg == nil {
		return false, ErrSubscriberNotFound
	}
	sub, ok := reg.Lookup(args.ConsumerName, args.EventType)
	if !ok {
		return false, fmt.Errorf("%w: (%q, %q)", ErrSubscriberNotFound, args.ConsumerName, args.EventType)
	}

	evt := StoredEvent{
		ID:          args.EventID,
		Source:      args.Source,
		Type:        args.EventType,
		TeamID:      args.TeamID,
		Subject:     args.Subject,
		OccurredAt:  args.OccurredAt,
		TraceParent: strings.TrimSpace(args.TraceParent),
		RequestID:   captureRequestID(ctx, args.RequestID),
		Payload:     slices.Clone(args.Payload),
	}
	return dispatchSubscriberWithTelemetry(ctx, transactor, sub, evt, reg.telemetry)
}

// Register validates and registers sub, panicking on blank consumer names, invalid handler combinations
// (zero or multiple of HandleTx, HandleGlobalTx, HandleEffect set), empty event type lists, or duplicate (Name, EventType) pairs.
func (r *SubscriberRegistry) Register(sub Subscriber) {
	name := strings.TrimSpace(sub.Name)
	if name == "" {
		panic("events: subscriber Name must not be empty")
	}
	setCount := subscriberHandlerCount(sub)
	if setCount != 1 {
		panic(fmt.Sprintf("events: subscriber %q must set exactly one of HandleTx, HandleGlobalTx, or HandleEffect (got %d)", name, setCount))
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

	queue := strings.TrimSpace(sub.Queue)
	if queue == "" {
		queue = DefaultQueue
	}

	cleanSub := Subscriber{
		Name:           name,
		EventTypes:     normalizedTypes,
		Queue:          queue,
		HandleTx:       sub.HandleTx,
		HandleGlobalTx: sub.HandleGlobalTx,
		HandleEffect:   sub.HandleEffect,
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

// Queues returns the sorted unique River queue names declared across all registered subscribers.
func (r *SubscriberRegistry) Queues() []string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	seen := make(map[string]bool, len(r.subscribers))
	var out []string
	for _, sub := range r.subscribers {
		q := strings.TrimSpace(sub.Queue)
		if q == "" {
			q = DefaultQueue
		}
		if !seen[q] {
			seen[q] = true
			out = append(out, q)
		}
	}
	r.mu.RUnlock()
	slices.Sort(out)
	return out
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

func subscriberPairKey(name, eventType string) string {
	return name + "\x00" + eventType
}

func subscriberHandlerCount(sub Subscriber) int {
	setCount := 0
	if sub.HandleTx != nil {
		setCount++
	}
	if sub.HandleGlobalTx != nil {
		setCount++
	}
	if sub.HandleEffect != nil {
		setCount++
	}
	return setCount
}

func claimEventInbox(ctx context.Context, dbtx raw.DBTX, name string, eventID uuid.UUID) (bool, error) {
	tag, execErr := dbtx.Exec(
		ctx,
		`INSERT INTO public.sys_event_inbox (consumer_name, event_id)
		 VALUES ($1, $2)
		 ON CONFLICT (consumer_name, event_id) DO NOTHING`,
		name,
		eventID,
	)
	if execErr != nil {
		return false, fmt.Errorf("events: claim sys_event_inbox (%s, %s): %w", name, eventID, execErr)
	}
	return tag.RowsAffected() > 0, nil
}

func dispatchSubscriberTx(
	ctx context.Context,
	transactor db.TeamTransactor,
	name string,
	handleTx func(ctx context.Context, tx db.Tx, evt StoredEvent) error,
	evt StoredEvent,
) (bool, error) {
	executed := false
	err := transactor.WithinTeamTx(ctx, evt.TeamID, nil, func(txCtx context.Context, tx db.Tx) error {
		claimed, claimErr := claimEventInbox(txCtx, raw.UnwrapTx(tx), name, evt.ID)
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
	name string,
	handleGlobalTx func(ctx context.Context, tx db.GlobalTx, evt StoredEvent) error,
	evt StoredEvent,
) (bool, error) {
	executed := false
	err := transactor.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		claimed, claimErr := claimEventInbox(txCtx, raw.UnwrapGlobalTx(tx), name, evt.ID)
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
	name string,
	handleEffect func(ctx context.Context, evt StoredEvent) error,
	evt StoredEvent,
) (bool, error) {
	alreadyProcessed, err := isInboxClaimed(ctx, transactor, name, evt)
	if err != nil || alreadyProcessed {
		return false, err
	}
	if effectErr := handleEffect(ctx, evt); effectErr != nil {
		return false, fmt.Errorf("events: subscriber %q effect failed on %s (%s): %w", name, evt.Type, evt.ID, effectErr)
	}
	// Detach from late job-deadline cancellation so a succeeded external effect still records its inbox claim.
	claimCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), inboxClaimTimeout)
	defer cancel()
	if err := recordInboxClaim(claimCtx, transactor, name, evt); err != nil {
		return false, err
	}
	return true, nil
}

func isInboxClaimed(ctx context.Context, transactor db.Transactor, name string, evt StoredEvent) (bool, error) {
	checkInbox := func(txCtx context.Context, dbtx raw.DBTX) (bool, error) {
		var marker int
		scanErr := dbtx.QueryRow(
			txCtx,
			`SELECT 1 FROM public.sys_event_inbox WHERE consumer_name = $1 AND event_id = $2`,
			name,
			evt.ID,
		).Scan(&marker)
		if scanErr != nil {
			if errors.Is(scanErr, pgx.ErrNoRows) {
				return false, nil
			}
			return false, fmt.Errorf("events: check sys_event_inbox (%s, %s): %w", name, evt.ID, scanErr)
		}
		return true, nil
	}

	var alreadyProcessed bool
	if evt.TeamID == uuid.Nil() {
		err := transactor.WithinGlobalRead(ctx, nil, func(txCtx context.Context, r db.GlobalReader) error {
			var checkErr error
			alreadyProcessed, checkErr = checkInbox(txCtx, raw.UnwrapGlobalReader(r))
			return checkErr
		})
		return alreadyProcessed, err
	}
	err := transactor.WithinTeamRead(ctx, evt.TeamID, func(txCtx context.Context, r db.Reader) error {
		var checkErr error
		alreadyProcessed, checkErr = checkInbox(txCtx, raw.UnwrapReader(r))
		return checkErr
	})
	return alreadyProcessed, err
}

func recordInboxClaim(ctx context.Context, transactor db.Transactor, name string, evt StoredEvent) error {
	if evt.TeamID == uuid.Nil() {
		return transactor.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
			_, recErr := claimEventInbox(txCtx, raw.UnwrapGlobalTx(tx), name, evt.ID)
			return recErr
		})
	}
	return transactor.WithinTeamTx(ctx, evt.TeamID, nil, func(txCtx context.Context, tx db.Tx) error {
		_, recErr := claimEventInbox(txCtx, raw.UnwrapTx(tx), name, evt.ID)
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
