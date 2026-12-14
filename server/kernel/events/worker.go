package events

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

const (
	// DefaultDeliverTimeout is the default per-job timeout applied by DeliverWorker when none is configured.
	DefaultDeliverTimeout = 30 * time.Second
	// DefaultDeliverMaxAttempts is the default retry attempt budget for domain event subscriber deliveries.
	DefaultDeliverMaxAttempts = 12
	// DefaultDeliverQueueWorkers is the default River worker capacity for the domain_events queue.
	DefaultDeliverQueueWorkers = 12

	metricEventsDiscarded = "events.deliver.discarded"
)

// ErrDeliverWorkerNotConfigured indicates DeliverWorker was constructed without a db.Transactor.
var ErrDeliverWorkerNotConfigured = errors.New("events: deliver worker requires a non-nil transactor")

// DeliverWorkerOption customizes DeliverWorker construction.
type DeliverWorkerOption func(*DeliverWorker)

// DeliverWorker dispatches DeliverEventJobArgs to registered subscribers through the kernel/jobs facade.
type DeliverWorker struct {
	transactor       db.Transactor
	subscribers      *SubscriberRegistry
	timeout          time.Duration
	logger           *slog.Logger
	meterProvider    metric.MeterProvider
	discardedCounter metric.Int64Counter
}

// WithDeliverTimeout overrides the per-job execution timeout for DeliverWorker.
func WithDeliverTimeout(timeout time.Duration) DeliverWorkerOption {
	return func(w *DeliverWorker) {
		if timeout > 0 {
			w.timeout = timeout
		}
	}
}

// WithDeliverLogger attaches an optional structured logger for delivery and discard observability.
func WithDeliverLogger(logger *slog.Logger) DeliverWorkerOption {
	return func(w *DeliverWorker) {
		if logger != nil {
			w.logger = logger
		}
	}
}

// WithDeliverMeterProvider overrides the OTel MeterProvider used by DeliverWorker discard metrics.
func WithDeliverMeterProvider(mp metric.MeterProvider) DeliverWorkerOption {
	return func(w *DeliverWorker) {
		if mp != nil {
			w.meterProvider = mp
		}
	}
}

// NewDeliverWorker constructs a worker that delivers transactional domain events to registered subscribers.
func NewDeliverWorker(transactor db.Transactor, subscribers *SubscriberRegistry, opts ...DeliverWorkerOption) *DeliverWorker {
	w := &DeliverWorker{
		transactor:  transactor,
		subscribers: subscribers,
		timeout:     DefaultDeliverTimeout,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(w)
		}
	}
	mp := w.meterProvider
	if mp == nil {
		mp = otel.GetMeterProvider()
	}
	cnt, err := mp.Meter(eventsScopeName).Int64Counter(
		metricEventsDiscarded,
		metric.WithUnit(metricUnitEvent),
		metric.WithDescription("Count of domain event delivery jobs permanently discarded after exhausting retries or cancellation."),
	)
	if err != nil {
		otel.Handle(fmt.Errorf("events: create discarded counter: %w", err))
	} else {
		w.discardedCounter = cnt
	}
	return w
}

// RegisterDeliverTask constructs a DeliverWorker and registers its guarded jobs.TaskSpec on reg.
// When queue is zero, DefaultQueue (domain_events) is defined automatically if absent.
func RegisterDeliverTask(
	reg *jobs.Registry,
	queue jobs.Queue,
	transactor db.Transactor,
	subscribers *SubscriberRegistry,
	opts ...DeliverWorkerOption,
) {
	NewDeliverWorker(transactor, subscribers, opts...).Register(reg, queue)
}

// Timeout returns the configured per-job delivery timeout (defaulting to DefaultDeliverTimeout).
func (w *DeliverWorker) Timeout() time.Duration {
	if w != nil && w.timeout > 0 {
		return w.timeout
	}
	return DefaultDeliverTimeout
}

// TaskSpec builds the guarded jobs.TaskSpec for DeliverEventJobArgs with RecoveryOnDiscard.
func (w *DeliverWorker) TaskSpec() jobs.TaskSpec[DeliverEventJobArgs] {
	return jobs.TaskSpec[DeliverEventJobArgs]{
		Timeout:   w.Timeout(),
		Recovery:  jobs.Recovery{Kind: jobs.RecoveryOnDiscard},
		Handle:    w.Handle,
		OnDiscard: w.OnDiscard,
	}
}

// Register attaches DeliverWorker to reg using jobs.RegisterTask (ensuring domain_events exists when queue is zero).
func (w *DeliverWorker) Register(reg *jobs.Registry, queue jobs.Queue) {
	if reg == nil {
		return
	}
	if queue.IsZero() {
		reg.DefineQueueIfAbsent(DefaultQueue, DefaultDeliverQueueWorkers)
	}
	jobs.RegisterTask(reg, w.TaskSpec())
}

// Handle resolves and dispatches the targeted subscriber for job.Args idempotently.
// It fails closed with ErrDeliverWorkerNotConfigured when no db.Transactor is configured.
func (w *DeliverWorker) Handle(ctx context.Context, job jobs.Job[DeliverEventJobArgs]) error {
	if w == nil || w.transactor == nil {
		return ErrDeliverWorkerNotConfigured
	}
	executed, err := DeliverSubscriberEvent(ctx, w.transactor, w.subscribers, job.Args)
	if err != nil {
		return err
	}
	if w.logger != nil {
		w.logger.InfoContext(ctx, "domain_event_delivered",
			slog.String("consumer_name", job.Args.ConsumerName),
			slog.String("event_id", job.Args.EventID.String()),
			slog.String("event_type", job.Args.EventType),
			slog.String("team_id", job.Args.TeamID.String()),
			slog.Bool("executed", executed),
		)
	}
	return nil
}

// OnDiscard emits a structured error log and increments events.deliver.discarded when a delivery job
// permanently exhausts retries or is cancelled.
func (w *DeliverWorker) OnDiscard(ctx context.Context, job jobs.Job[DeliverEventJobArgs], lastErr error) error {
	if w == nil {
		return nil
	}
	if w.discardedCounter != nil && ctx != nil {
		w.discardedCounter.Add(
			ctx,
			1,
			metric.WithAttributes(
				attribute.String(attrConsumer, job.Args.ConsumerName),
				attribute.String(attrEventType, job.Args.EventType),
			),
		)
	}
	if w.logger != nil {
		attrs := []slog.Attr{
			slog.String("consumer_name", job.Args.ConsumerName),
			slog.String("event_id", job.Args.EventID.String()),
			slog.String("event_type", job.Args.EventType),
			slog.String("team_id", job.Args.TeamID.String()),
			slog.Int64("job_id", job.ID),
			slog.Int("attempt", job.Attempt),
			slog.Int("max_attempts", job.MaxAttempts),
		}
		if lastErr != nil {
			attrs = append(attrs, slog.String("error", lastErr.Error()))
		}
		w.logger.LogAttrs(ctx, slog.LevelError, "domain_event_delivery_discarded", attrs...)
	}
	return nil
}
