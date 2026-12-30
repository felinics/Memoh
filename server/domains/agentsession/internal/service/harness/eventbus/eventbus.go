// Package eventbus coordinates dedicated-database dynamic events, session completion
// lifecycle relay, delivery reconciliation, and expired-event GC.
package eventbus

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/metric"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	// DefaultImmediateDeliveryBudget bounds total wall-clock time spent on post-commit immediate delivery.
	DefaultImmediateDeliveryBudget = 5 * time.Second
	// DefaultImmediateDeliveryMaxListeners caps how many listeners are pushed synchronously after Occur.
	DefaultImmediateDeliveryMaxListeners int32 = store.DefaultImmediateDeliveryMaxListeners
)

var (
	// ErrDynamicEventsDisabled reports that the dedicated events database pool is not configured.
	ErrDynamicEventsDisabled = errors.New("eventbus: dynamic event database is not configured")

	_ eventbuspub.Publisher = (*publisherAdapter)(nil)
)

// EventsTransactor is the minimal database contract required for the dedicated events database.
// It is satisfied directly by *db.Pool configured for role_worker with role_system_ro membership.
type EventsTransactor interface {
	db.TenantTransactor
	db.SystemReadRunner
}

// Config configures AgentEventBus defaults, drain admission state, and observability.
type Config struct {
	Logger                        *slog.Logger
	MeterProvider                 metric.MeterProvider
	Now                           func() time.Time
	AcceptNewDynamicWaits         *bool
	ImmediateDeliveryBudget       time.Duration
	ImmediateDeliveryMaxListeners int32
	DefaultEventTTL               time.Duration
	DefaultEventGrace             time.Duration
}

// RegisterAndReadRequest registers a dynamic wait against one or more dynamic event identifiers.
type RegisterAndReadRequest struct {
	Wait                domain.EventWaitKey
	EventIDs            []string
	CompletionMinSeq    map[string]int64
	CompletionAfterSeq  map[string]int64
	TimeoutAt           time.Time
	EventDeadline       time.Time
	AllowPartial        bool
	DeferredCompletions map[string]bool
}

// OccurRequest records one external one-shot dynamic event occurrence and triggers bounded
// post-commit EventReady delivery.
type OccurRequest struct {
	TenantID uuid.UUID
	EventID  string
	Payload  jsontext.Value
	Deadline time.Time
}

// OccurResult summarizes an Occur transaction and its bounded post-commit delivery outcomes.
type OccurResult struct {
	Event             domain.DynamicEvent
	AlreadyOccurred   bool
	NotifiedListeners int64
	DeliveredCount    int
	DeferredCount     int
}

// ResetCompletionRequest applies a primary-committed monotonic completion reset in the events database.
type ResetCompletionRequest struct {
	TenantID  uuid.UUID
	SessionID public.SessionID
	Seq       int64
}

// OccurCompletionRequest applies a primary-committed monotonic completion occurrence in the events database.
type OccurCompletionRequest struct {
	TenantID      uuid.UUID
	SessionID     public.SessionID
	Seq           int64
	SourceEventID string
	Payload       jsontext.Value
	Deadline      time.Time
}

// OccurCompletionResult summarizes an OccurCompletion transaction and its bounded immediate delivery outcomes.
type OccurCompletionResult struct {
	Status            store.CompletionApplyStatus
	AppliedSeq        int64
	Event             *domain.DynamicEvent
	NotifiedListeners int64
	DeliveredCount    int
	DeferredCount     int
}

// ResolveWaitEventRequest resolves an EventReady control for one exact wait instance.
type ResolveWaitEventRequest struct {
	Wait               domain.EventWaitKey
	EventID            string
	CompletionSourceID string
}

// InspectForTimeoutRequest performs a locked current-state check before settling a wait timeout.
type InspectForTimeoutRequest struct {
	Wait                domain.EventWaitKey
	EventIDs            []string
	CompletionMinSeq    map[string]int64
	CompletionAfterSeq  map[string]int64
	RequireListeners    bool
	AllowPartial        bool
	DeferredCompletions map[string]bool
}

// AgentEventBus coordinates dynamic event waits, external occurrences, and internal completion
// lifecycle updates against the dedicated AgentSession events PostgreSQL database.
//
// Ordinary dynamic events follow a one-shot lifecycle with fixed post-occurrence TTL, while
// session completion addresses ("session:<session_id>:complete") support monotonic ResetCompletion
// and OccurCompletion updates with frozen per-listener delivery facts.
type AgentEventBus struct {
	eventsPool            EventsTransactor
	store                 *store.EventStore
	delivery              turncontrol.SystemDelivery
	cfg                   Config
	acceptNewDynamicWaits bool
	metrics               *busMetrics
}

type immediateDeliverySummary struct {
	delivered int
	deferred  int
}

type publisherAdapter struct {
	bus *AgentEventBus
}

// New constructs an AgentEventBus bound to the optional events pool, event store, and system control deliverer.
// When eventsPool is nil, empty-event timeout inspection remains usable while dynamic event operations fail
// closed with ErrDynamicEventsDisabled.
func New(
	eventsPool EventsTransactor,
	eventsStore *store.EventStore,
	delivery turncontrol.SystemDelivery,
	cfg Config,
) *AgentEventBus {
	if eventsStore == nil {
		eventsStore = store.NewEventStore()
	}
	cfg.Logger = eventLogger(cfg.Logger)
	cfg.ImmediateDeliveryBudget = positiveOr(cfg.ImmediateDeliveryBudget, DefaultImmediateDeliveryBudget)
	cfg.ImmediateDeliveryMaxListeners = positiveOr(cfg.ImmediateDeliveryMaxListeners, DefaultImmediateDeliveryMaxListeners)
	cfg.DefaultEventTTL = positiveOr(cfg.DefaultEventTTL, store.DefaultEventRetentionTTL)
	cfg.DefaultEventGrace = positiveOr(cfg.DefaultEventGrace, store.DefaultEventRetentionGrace)
	return &AgentEventBus{
		eventsPool:            eventsPool,
		store:                 eventsStore,
		delivery:              delivery,
		cfg:                   cfg,
		acceptNewDynamicWaits: cfg.AcceptNewDynamicWaits == nil || *cfg.AcceptNewDynamicWaits,
		metrics:               newBusMetrics(cfg.MeterProvider),
	}
}

// DynamicEnabled reports whether the dedicated dynamic event database is configured on this bus.
func (b *AgentEventBus) DynamicEnabled() bool {
	return b != nil && b.eventsPool != nil
}

// AcceptsNewDynamicWaits reports whether newly issued dynamic await_event calls should be admitted.
// Returns false both when dynamic events are disabled and during two-phase drain mode
// (enabled=true, accept_new_dynamic_waits=false).
func (b *AgentEventBus) AcceptsNewDynamicWaits() bool {
	return b.DynamicEnabled() && b.acceptNewDynamicWaits
}

// Publisher returns the narrow public/eventbus.Publisher adapter for external dynamic event producers.
// Returns nil when the bus is nil or dynamic events are disabled.
func (b *AgentEventBus) Publisher() eventbuspub.Publisher {
	if !b.DynamicEnabled() {
		return nil
	}
	return &publisherAdapter{bus: b}
}

// RegisterAndRead registers one wait or returns its first visible event.
func (b *AgentEventBus) RegisterAndRead(ctx context.Context, req RegisterAndReadRequest) (domain.EventResolution, error) {
	res, err := b.RegisterAndReadBatch(ctx, []RegisterAndReadRequest{req})
	if err != nil {
		return domain.EventResolution{}, err
	}
	return res[0], nil
}

// RegisterAndReadBatch registers all waits in one tenant transaction, in request order.
func (b *AgentEventBus) RegisterAndReadBatch(ctx context.Context, requests []RegisterAndReadRequest) ([]domain.EventResolution, error) {
	waits := make([]store.EventWaitParams, len(requests))
	for i, req := range requests {
		waits[i] = store.EventWaitParams{
			Wait: req.Wait, EventIDs: req.EventIDs,
			CompletionMinSeq: req.CompletionMinSeq, CompletionAfterSeq: req.CompletionAfterSeq,
			TimeoutAt: req.TimeoutAt, EventDeadline: b.resolveRegisterDeadline(req.EventDeadline, req.TimeoutAt),
			AllowPartial: req.AllowPartial, DeferredCompletions: req.DeferredCompletions,
		}
	}
	return b.resolveBatch(ctx, waits, true)
}

// Occur durably records an external one-shot dynamic event occurrence in a tenant-scoped transaction
// and then performs bounded best-effort EventReady delivery.
// Session completion addresses are rejected and must go through OccurCompletion.
func (b *AgentEventBus) Occur(ctx context.Context, req OccurRequest) (OccurResult, error) {
	if err := b.requireDynamic(); err != nil {
		return OccurResult{}, err
	}
	if req.TenantID == uuid.Nil() {
		return OccurResult{}, apperr.FieldError(public.CodeInvalidInput, "invalid event occurrence", "tenant_id", apperr.ViolationRequired, "tenant_id must not be nil")
	}
	storeRes, err := tenantWrite(ctx, b.eventsPool, req.TenantID, func(c context.Context, tx db.Tx) (store.OccurEventResult, error) {
		return b.store.Occur(c, tx, store.OccurEventParams{
			TenantID:                req.TenantID,
			EventID:                 req.EventID,
			Payload:                 req.Payload,
			Deadline:                req.Deadline,
			Retention:               b.cfg.DefaultEventTTL,
			Now:                     explicitTime(b.cfg.Now),
			ImmediateCandidateLimit: b.cfg.ImmediateDeliveryMaxListeners,
		})
	})
	if err != nil {
		return OccurResult{}, err
	}

	b.metrics.recordOccur(ctx, storeRes.AlreadyOccurred)
	summary := b.deliverImmediateCandidates(ctx, storeRes.NotifiedCount, storeRes.ImmediateCandidates)
	return OccurResult{
		Event:             storeRes.Event,
		AlreadyOccurred:   storeRes.AlreadyOccurred,
		NotifiedListeners: storeRes.NotifiedCount,
		DeliveredCount:    summary.delivered,
		DeferredCount:     summary.deferred,
	}, nil
}

// ResetCompletion applies a primary-committed monotonic Reset intent onto session:<session_id>:complete.
func (b *AgentEventBus) ResetCompletion(ctx context.Context, req ResetCompletionRequest) (store.ResetCompletionResult, error) {
	if err := b.requireDynamic(); err != nil {
		return store.ResetCompletionResult{}, err
	}
	res, err := tenantWrite(ctx, b.eventsPool, req.TenantID, func(c context.Context, tx db.Tx) (store.ResetCompletionResult, error) {
		return b.store.ResetCompletion(c, tx, store.ResetCompletionParams{
			TenantID:  req.TenantID,
			SessionID: req.SessionID,
			Seq:       req.Seq,
			Now:       explicitTime(b.cfg.Now),
		})
	})
	if err != nil {
		return store.ResetCompletionResult{}, err
	}
	b.metrics.recordCompletionOp(ctx, "reset")
	return res, nil
}

// OccurCompletion applies a primary-committed monotonic Complete intent onto session:<session_id>:complete,
// freezing all pending listeners inside the transaction and running bounded post-commit immediate delivery.
func (b *AgentEventBus) OccurCompletion(ctx context.Context, req OccurCompletionRequest) (OccurCompletionResult, error) {
	if err := b.requireDynamic(); err != nil {
		return OccurCompletionResult{}, err
	}
	storeRes, err := tenantWrite(ctx, b.eventsPool, req.TenantID, func(c context.Context, tx db.Tx) (store.OccurCompletionResult, error) {
		return b.store.OccurCompletion(c, tx, store.OccurCompletionParams{
			TenantID:                req.TenantID,
			SessionID:               req.SessionID,
			Seq:                     req.Seq,
			SourceEventID:           req.SourceEventID,
			Payload:                 req.Payload,
			Deadline:                req.Deadline,
			Retention:               b.cfg.DefaultEventTTL,
			Now:                     explicitTime(b.cfg.Now),
			ImmediateCandidateLimit: b.cfg.ImmediateDeliveryMaxListeners,
		})
	})
	if err != nil {
		return OccurCompletionResult{}, err
	}

	b.metrics.recordCompletionOp(ctx, "complete")
	summary := b.deliverImmediateCandidates(ctx, storeRes.NotifiedCount, storeRes.ImmediateCandidates)
	return OccurCompletionResult{
		Status:            storeRes.Status,
		AppliedSeq:        storeRes.AppliedSeq,
		Event:             storeRes.Event,
		NotifiedListeners: storeRes.NotifiedCount,
		DeliveredCount:    summary.delivered,
		DeferredCount:     summary.deferred,
	}, nil
}

// ResolveWaitEvent reads the authoritative occurrence bound to req.Wait and req.EventID.
// For completion addresses, it reads only the result bound to that listener.
func (b *AgentEventBus) ResolveWaitEvent(ctx context.Context, req ResolveWaitEventRequest) (domain.DynamicEvent, bool, error) {
	if err := b.requireDynamic(); err != nil {
		return domain.DynamicEvent{}, false, err
	}
	wait, err := normalizeWait(req.Wait)
	if err != nil {
		return domain.DynamicEvent{}, false, err
	}
	req.Wait = wait
	return readOne(ctx, b.eventsPool, wait.TenantID, func(c context.Context, r db.Reader) (domain.DynamicEvent, bool, error) {
		return b.store.ResolveWaitEvent(c, r, store.ResolveWaitEventParams(req))
	})
}

// InspectForTimeout checks a single wait without creating listeners.
func (b *AgentEventBus) InspectForTimeout(ctx context.Context, req InspectForTimeoutRequest) (domain.EventResolution, error) {
	res, err := b.InspectForTimeoutBatch(ctx, []InspectForTimeoutRequest{req})
	if err != nil {
		return domain.EventResolution{}, err
	}
	return res[0], nil
}

// InspectForTimeoutBatch checks a tenant's parked waits under one set of locks.
func (b *AgentEventBus) InspectForTimeoutBatch(ctx context.Context, requests []InspectForTimeoutRequest) ([]domain.EventResolution, error) {
	waits := make([]store.EventWaitParams, len(requests))
	for i, req := range requests {
		waits[i] = store.EventWaitParams{
			Wait: req.Wait, EventIDs: req.EventIDs, RequireListeners: req.RequireListeners,
			CompletionMinSeq: req.CompletionMinSeq, CompletionAfterSeq: req.CompletionAfterSeq,
			AllowPartial: req.AllowPartial, DeferredCompletions: req.DeferredCompletions,
		}
	}
	return b.resolveBatch(ctx, waits, false)
}

// GetEvent reads the current event, not a previous completion pinned by a wait.
func (b *AgentEventBus) GetEvent(ctx context.Context, tenantID uuid.UUID, eventID string) (domain.DynamicEvent, bool, error) {
	if err := b.requireDynamic(); err != nil {
		return domain.DynamicEvent{}, false, err
	}
	if tenantID == uuid.Nil() {
		return domain.DynamicEvent{}, false, apperr.FieldError(public.CodeInvalidInput, "invalid event lookup", "tenant_id", apperr.ViolationRequired, "tenant_id must not be nil")
	}
	return readOne(ctx, b.eventsPool, tenantID, func(c context.Context, r db.Reader) (domain.DynamicEvent, bool, error) {
		return b.store.GetEvent(c, r, tenantID, eventID)
	})
}

// DeleteWaitListeners removes the exact wait from its watched event rows.
func (b *AgentEventBus) DeleteWaitListeners(ctx context.Context, wait domain.EventWaitKey, eventIDs []string) (int64, error) {
	if len(eventIDs) == 0 {
		return 0, nil
	}
	if err := b.requireDynamic(); err != nil {
		return 0, err
	}
	norm, err := normalizeWait(wait)
	if err != nil {
		return 0, err
	}
	return tenantWrite(ctx, b.eventsPool, norm.TenantID, func(c context.Context, tx db.Tx) (int64, error) {
		return b.store.DeleteWaitListeners(c, tx, norm, eventIDs)
	})
}

func normalizeWait(wait domain.EventWaitKey) (domain.EventWaitKey, error) {
	norm, err := wait.Normalized()
	if err != nil {
		return norm, apperr.WrapFieldError(err, public.CodeInvalidInput, "invalid wait key", "wait", apperr.ViolationInvalidFormat, "wait key requires valid tenant_id, session_id, and instance_id")
	}
	return norm, nil
}

func readOne[T any](ctx context.Context, pool db.TenantTransactor, tenant uuid.UUID, read func(context.Context, db.Reader) (T, bool, error)) (T, bool, error) {
	var value T
	var found bool
	err := db.SingleTenantRead(ctx, pool, tenant, func(c context.Context, r db.Reader) error {
		var queryErr error
		value, found, queryErr = read(c, r)
		return queryErr
	})
	if err != nil {
		var zero T
		return zero, false, err
	}
	return value, found, nil
}

func tenantWrite[T any](ctx context.Context, pool db.TenantTransactor, tenant uuid.UUID, write func(context.Context, db.Tx) (T, error)) (T, error) {
	var value T
	err := pool.WithinTenantTx(ctx, tenant, nil, func(c context.Context, tx db.Tx) error {
		var writeErr error
		value, writeErr = write(c, tx)
		return writeErr
	})
	return value, err
}

func (b *AgentEventBus) resolveBatch(ctx context.Context, waits []store.EventWaitParams, register bool) ([]domain.EventResolution, error) {
	outcomes := b.metrics.timeoutChecks
	if register {
		outcomes = b.metrics.registrations
	}
	var results []domain.EventResolution
	read := func(ctx context.Context, tx db.Tx) error {
		var err error
		results, err = b.store.ResolveWaitBatch(ctx, tx, waits, register, explicitTime(b.cfg.Now))
		return err
	}
	var err error
	if slices.ContainsFunc(waits, func(w store.EventWaitParams) bool { return len(w.EventIDs) > 0 }) {
		if err = b.requireDynamic(); err == nil {
			err = b.eventsPool.WithinTenantTx(ctx, waits[0].Wait.TenantID, nil, read)
		}
	} else {
		// Timer-only waits need validation but no events pool.
		var zeroTx db.Tx
		err = read(ctx, zeroTx)
	}
	if err != nil {
		outcomes.add(ctx, "error", 1)
		return nil, err
	}
	for _, result := range results {
		if result.Occurred {
			outcomes.add(ctx, "occurred", 1)
		} else {
			outcomes.add(ctx, "pending", 1)
		}
	}
	return results, nil
}

func (b *AgentEventBus) requireDynamic() error {
	if b == nil || b.eventsPool == nil || b.store == nil {
		return apperr.Wrap(ErrDynamicEventsDisabled, apperr.KindPrecondition, public.CodeStoreFailed, "dynamic event database is not configured")
	}
	return nil
}

func explicitTime(now func() time.Time) time.Time {
	if now != nil {
		return now().UTC()
	}
	return time.Time{}
}

func (b *AgentEventBus) resolveRegisterDeadline(explicit, timeoutAt time.Time) time.Time {
	if !explicit.IsZero() {
		return explicit.UTC()
	}
	return timeoutAt.UTC().Add(b.cfg.DefaultEventGrace)
}

// Push after commit. A failed or interrupted push leaves the listener intact.
func (b *AgentEventBus) deliverImmediateCandidates(
	ctx context.Context,
	totalNotified int64,
	candidates []domain.EventListener,
) immediateDeliverySummary {
	if totalNotified == 0 {
		return immediateDeliverySummary{}
	}
	budget, cancel := context.WithTimeout(ctx, b.cfg.ImmediateDeliveryBudget)
	defer cancel()
	var summary immediateDeliverySummary
	for _, l := range candidates {
		if b.delivery == nil || budget.Err() != nil {
			break
		}
		b.deliverOneImmediateCandidate(budget, l, &summary)
	}
	// Failed, unvisited and over-cap listeners all remain visible to reconciliation.
	summary.deferred = int(totalNotified) - summary.delivered
	b.metrics.immediatePush.add(ctx, "deferred", int64(summary.deferred))
	b.metrics.immediatePush.add(ctx, "delivered", int64(summary.delivered))
	return summary
}

func (b *AgentEventBus) deliverOneImmediateCandidate(
	ctx context.Context,
	l domain.EventListener,
	summary *immediateDeliverySummary,
) {
	err := deliverReady(ctx, b.delivery, l)
	if err == nil {
		summary.delivered++
	} else {
		b.cfg.Logger.WarnContext(ctx, "eventbus immediate EventReady delivery deferred to reconciliation worker",
			slog.String("tenant_id", l.TenantID.String()),
			slog.String("session_id", l.ListenerSessionID.String()),
			slog.String("instance_id", l.InstanceID),
			slog.String("event_id", l.EventID),
			slog.Bool("turn_conflict", errors.Is(err, store.ErrTurnConflict)),
			slog.Any("error", err),
		)
	}
}

func (p *publisherAdapter) Occur(ctx context.Context, req eventbuspub.OccurRequest) (eventbuspub.OccurResult, error) {
	if err := req.Validate(); err != nil {
		return eventbuspub.OccurResult{}, err
	}
	if p == nil || !p.bus.DynamicEnabled() {
		return eventbuspub.OccurResult{}, eventbuspub.ErrDisabled
	}
	res, err := p.bus.Occur(ctx, OccurRequest{
		TenantID: req.TenantID,
		EventID:  req.EventID.String(),
		Payload:  req.Payload,
	})
	if err != nil {
		return eventbuspub.OccurResult{}, mapPublisherError(err)
	}
	return eventbuspub.OccurResult{
		AlreadyOccurred: res.AlreadyOccurred,
	}, nil
}

func mapPublisherError(err error) error {
	switch {
	case errors.Is(err, ErrDynamicEventsDisabled):
		return eventbuspub.ErrDisabled
	case errors.Is(err, store.ErrCompletionProtocolViolation):
		return eventbuspub.ErrUnsupportedEventKind
	case errors.Is(err, domain.ErrInvalidEventPayload):
		return eventbuspub.ErrInvalidPayload
	case errors.Is(err, domain.ErrInvalidEventID):
		return eventbuspub.ErrInvalidEventID
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%w: %w", eventbuspub.ErrUnavailable, err)
	default:
		if ae, ok := errors.AsType[*apperr.Error](err); ok {
			switch ae.Code {
			case public.CodeInvalidPayload:
				return eventbuspub.ErrInvalidPayload
			case public.CodeInvalidInput:
				return eventbuspub.ErrInvalidRequest
			}
		}
		return eventbuspub.ErrUnavailable
	}
}

func positiveOr[T ~int | ~int32 | ~int64](v, fallback T) T {
	if v > 0 {
		return v
	}
	return fallback
}

func eventLogger(logger *slog.Logger) *slog.Logger {
	if logger == nil {
		return slog.New(slog.DiscardHandler)
	}
	return logger
}
