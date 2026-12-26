// Package metrics registers and records OpenTelemetry instruments and live gauges for AgentCore session workers.
package metrics

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

const (
	// MeterScope is the canonical OpenTelemetry instrumentation scope name for the agentsession domain.
	MeterScope = "github.com/felinics/memoh/v2/server/domains/agentsession"

	// MetricWorkerTurnsActive observes the number of currently occupied turn slots on this worker replica.
	MetricWorkerTurnsActive = "agentsession.worker.turns.active"
	// MetricWorkerTurnsLimit observes the configured maximum concurrent turn slots on this worker replica.
	MetricWorkerTurnsLimit = "agentsession.worker.turns.limit"
	// MetricWorkerDraining observes whether the worker replica is draining (0=serving, 1=draining).
	MetricWorkerDraining = "agentsession.worker.draining"
	// MetricWorkerSlotsSaturated counts wakeup backpressure events caused by full turn slot capacity.
	MetricWorkerSlotsSaturated = "agentsession.worker.slots.saturated"
	// MetricWorkerTurnsOutcomes counts finished worker turn attempts by terminal outcome.
	MetricWorkerTurnsOutcomes = "agentsession.worker.turns.outcomes"
	// MetricWorkerTurnsDuration records end-to-end worker turn duration in seconds by terminal outcome.
	MetricWorkerTurnsDuration = "agentsession.worker.turns.duration"
	// MetricWorkerDrainDuration records graceful shutdown drain duration in seconds by drain outcome.
	MetricWorkerDrainDuration = "agentsession.worker.drain.duration"

	// SaturationSourceRiver identifies slot saturation observed while processing a River wakeup job.
	SaturationSourceRiver SaturationSource = "river"
	// SaturationSourceNudge identifies slot saturation observed while draining a Redis nudge wakeup.
	SaturationSourceNudge SaturationSource = "nudge"

	// TurnOutcomeCompleted marks a turn that settled locally without failure, cancellation, or handoff.
	TurnOutcomeCompleted TurnOutcome = "completed"
	// TurnOutcomeCancelled marks a turn settled as user- or context-cancelled.
	TurnOutcomeCancelled TurnOutcome = "cancelled"
	// TurnOutcomeFailed marks a turn settled with a non-cancelled, non-interrupted terminal failure.
	TurnOutcomeFailed TurnOutcome = "failed"
	// TurnOutcomeInterrupted marks a turn settled as interrupted after prior in-flight execution loss.
	TurnOutcomeInterrupted TurnOutcome = "interrupted"
	// TurnOutcomeHandoff marks an unsettled attempt entering handoff, not proof of delivery.
	TurnOutcomeHandoff TurnOutcome = "handoff"
	// TurnOutcomePanicked marks a turn aborted by a recovered panic.
	TurnOutcomePanicked TurnOutcome = "panicked"

	// DrainOutcomeDrained marks a clean shutdown without a confirmed handoff.
	DrainOutcomeDrained DrainOutcome = "drained"
	// DrainOutcomeHandedOff marks a clean shutdown with at least one confirmed handoff.
	DrainOutcomeHandedOff DrainOutcome = "handed_off"
	// DrainOutcomeTimeout marks a deadline exceeded during shutdown.
	DrainOutcomeTimeout DrainOutcome = "timeout"
	// DrainOutcomeFailed marks a non-timeout failure in River shutdown or turn handoff.
	DrainOutcomeFailed DrainOutcome = "failed"

	unitTurn    = "{turn}"
	unitState   = "{state}"
	unitEvent   = "{event}"
	unitSeconds = "s"

	attrSource  = "source"
	attrOutcome = "outcome"
)

// SaturationSource identifies the admission source that encountered full turn slot capacity.
type SaturationSource string

// TurnOutcome classifies the terminal execution outcome of a turn attempt on a worker.
type TurnOutcome string

// DrainOutcome classifies the terminal outcome of graceful worker shutdown draining.
type DrainOutcome string

// WorkerSnapshot captures a point-in-time view of worker slot occupancy and drain state.
type WorkerSnapshot struct {
	ActiveTurns int
	MaxTurns    int
	Draining    bool
}

// Recorder owns pure in-memory, low-cardinality OpenTelemetry instruments for an AgentCore worker replica.
type Recorder struct {
	meter  metric.Meter
	logger *slog.Logger

	slotsSaturated metric.Int64Counter
	turnsOutcomes  metric.Int64Counter
	turnsDuration  metric.Float64Histogram
	drainDuration  metric.Float64Histogram

	mu     sync.Mutex
	reg    metric.Registration
	closed bool
}

// New constructs a worker metrics Recorder bound to mp (falling back to the global MeterProvider when nil).
func New(mp metric.MeterProvider, logger *slog.Logger) *Recorder {
	if mp == nil {
		mp = otel.GetMeterProvider()
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	meter := mp.Meter(MeterScope)
	r := &Recorder{
		meter:  meter,
		logger: logger,
	}

	var err error
	r.slotsSaturated, err = meter.Int64Counter(
		MetricWorkerSlotsSaturated,
		metric.WithUnit(unitEvent),
		metric.WithDescription("Count of wakeup backpressure events caused by full worker turn slot capacity."),
	)
	r.logInitErr(MetricWorkerSlotsSaturated, err)

	r.turnsOutcomes, err = meter.Int64Counter(
		MetricWorkerTurnsOutcomes,
		metric.WithUnit(unitTurn),
		metric.WithDescription("Count of finished worker turn executions by terminal outcome."),
	)
	r.logInitErr(MetricWorkerTurnsOutcomes, err)

	r.turnsDuration, err = meter.Float64Histogram(
		MetricWorkerTurnsDuration,
		metric.WithUnit(unitSeconds),
		metric.WithDescription("End-to-end duration in seconds of worker turn executions by terminal outcome."),
	)
	r.logInitErr(MetricWorkerTurnsDuration, err)

	r.drainDuration, err = meter.Float64Histogram(
		MetricWorkerDrainDuration,
		metric.WithUnit(unitSeconds),
		metric.WithDescription("Duration in seconds of graceful worker shutdown draining by drain outcome."),
	)
	r.logInitErr(MetricWorkerDrainDuration, err)

	return r
}

// RegisterWorker registers observable OpenTelemetry gauges reading live worker slot occupancy and drain state.
// Re-registering replaces any prior callback registration; calling after Close is a no-op.
func (r *Recorder) RegisterWorker(snapshot func() WorkerSnapshot) error {
	if r == nil || snapshot == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	if r.reg != nil {
		_ = r.reg.Unregister()
		r.reg = nil
	}
	reg, err := r.registerWorkerGauges(snapshot)
	if err != nil {
		return err
	}
	r.reg = reg
	return nil
}

// RecordSlotSaturated increments agentsession.worker.slots.saturated for source by 1.
func (r *Recorder) RecordSlotSaturated(ctx context.Context, source SaturationSource) {
	if r == nil || r.slotsSaturated == nil {
		return
	}
	r.slotsSaturated.Add(ctx, 1, metric.WithAttributes(
		attribute.String(attrSource, string(source)),
	))
}

// RecordTurn records a finished turn outcome counter increment and duration observation.
func (r *Recorder) RecordTurn(ctx context.Context, outcome TurnOutcome, d time.Duration) {
	if r == nil {
		return
	}
	attrs := metric.WithAttributes(attribute.String(attrOutcome, string(outcome)))
	if r.turnsOutcomes != nil {
		r.turnsOutcomes.Add(ctx, 1, attrs)
	}
	if r.turnsDuration != nil {
		r.turnsDuration.Record(ctx, max(0.0, d.Seconds()), attrs)
	}
}

// RecordDrain records graceful worker shutdown drain duration by terminal drain outcome.
func (r *Recorder) RecordDrain(ctx context.Context, outcome DrainOutcome, d time.Duration) {
	if r == nil || r.drainDuration == nil {
		return
	}
	r.drainDuration.Record(ctx, max(0.0, d.Seconds()), metric.WithAttributes(
		attribute.String(attrOutcome, string(outcome)),
	))
}

// Close unregisters observable OpenTelemetry gauge callbacks idempotently.
func (r *Recorder) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	if r.reg == nil {
		return nil
	}
	err := r.reg.Unregister()
	r.reg = nil
	return err
}

func (r *Recorder) registerWorkerGauges(snapshot func() WorkerSnapshot) (metric.Registration, error) {
	activeGauge, err := r.meter.Int64ObservableGauge(
		MetricWorkerTurnsActive,
		metric.WithUnit(unitTurn),
		metric.WithDescription("Current number of occupied active turn slots on this worker replica."),
	)
	if err != nil {
		r.logInitErr(MetricWorkerTurnsActive, err)
		return nil, err
	}
	limitGauge, err := r.meter.Int64ObservableGauge(
		MetricWorkerTurnsLimit,
		metric.WithUnit(unitTurn),
		metric.WithDescription("Configured maximum concurrent turn slots on this worker replica."),
	)
	if err != nil {
		r.logInitErr(MetricWorkerTurnsLimit, err)
		return nil, err
	}
	drainingGauge, err := r.meter.Int64ObservableGauge(
		MetricWorkerDraining,
		metric.WithUnit(unitState),
		metric.WithDescription("Current worker replica draining state (0=serving, 1=draining)."),
	)
	if err != nil {
		r.logInitErr(MetricWorkerDraining, err)
		return nil, err
	}
	reg, err := r.meter.RegisterCallback(
		func(_ context.Context, obs metric.Observer) error {
			snap := snapshot()
			obs.ObserveInt64(activeGauge, int64(snap.ActiveTurns))
			obs.ObserveInt64(limitGauge, int64(snap.MaxTurns))
			var drainingVal int64
			if snap.Draining {
				drainingVal = 1
			}
			obs.ObserveInt64(drainingGauge, drainingVal)
			return nil
		},
		activeGauge,
		limitGauge,
		drainingGauge,
	)
	if err != nil {
		r.logInitErr("agentsession.worker.observable_gauges", err)
		return nil, err
	}
	return reg, nil
}

func (r *Recorder) logInitErr(name string, err error) {
	if err != nil && r.logger != nil {
		r.logger.Warn(
			"agentsession_metric_init_failed",
			slog.String("instrument", name),
			slog.String("error", err.Error()),
		)
	}
}
