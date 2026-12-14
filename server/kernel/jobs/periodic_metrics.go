package jobs

import (
	"context"
	"fmt"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

const (
	metricPeriodicDuration   = "jobs.periodic.duration"
	metricPeriodicRuns       = "jobs.periodic.runs"
	metricPeriodicDispatched = "jobs.periodic.dispatched"
	metricCleanupDeleted     = "jobs.cleanup.deleted"
	metricCleanupBudgetHit   = "jobs.cleanup.budget_hit"

	metricUnitRun = "{run}"
	metricUnitRow = "{row}"

	attrPeriodicID   = "periodic_id"
	attrPeriodicKind = "periodic_kind"
	attrTrigger      = "trigger"
	attrCleanupID    = "cleanup_id"

	periodicOutcomeCompleted = "completed"
	periodicOutcomeFailed    = "failed"
	periodicOutcomePanicked  = "panicked"

	periodicTriggerScheduled = "scheduled"
	periodicTriggerCatchUp   = "catch_up"
	periodicTriggerManual    = "manual"
)

type periodicInstruments struct {
	durationHist      metric.Float64Histogram
	runsCounter       metric.Int64Counter
	dispatchedCounter metric.Int64Counter
	cleanupDeleted    metric.Int64Counter
	cleanupBudgetHit  metric.Int64Counter
}

type periodicMetricsRecorder struct {
	mu          sync.Mutex
	mp          metric.MeterProvider
	initialized bool
	inst        periodicInstruments
}

func newPeriodicMetricsRecorder() *periodicMetricsRecorder {
	return &periodicMetricsRecorder{}
}

func observePeriodicRun(
	ctx context.Context,
	metrics *periodicMetricsRecorder,
	id string,
	kind PeriodicKind,
	fn func() error,
) error {
	start := time.Now()
	completed := false
	var runErr error
	defer func() {
		outcome := periodicOutcomePanicked
		if completed {
			if runErr != nil {
				outcome = periodicOutcomeFailed
			} else {
				outcome = periodicOutcomeCompleted
			}
		}
		metrics.recordRun(ctx, id, kind, outcome, time.Since(start).Seconds())
	}()
	runErr = fn()
	completed = true
	return runErr
}

func (p *periodicMetricsRecorder) setMeterProvider(mp metric.MeterProvider) {
	if p == nil || mp == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mp = mp
	p.initialized = false
}

func (p *periodicMetricsRecorder) recordRun(
	ctx context.Context,
	periodicID string,
	kind PeriodicKind,
	outcome string,
	durSeconds float64,
) {
	if p == nil || ctx == nil {
		return
	}
	inst := p.instruments()
	recCtx := context.WithoutCancel(ctx)
	opt := metric.WithAttributes(
		attribute.String(attrPeriodicID, periodicID),
		attribute.String(attrPeriodicKind, string(kind)),
		attribute.String(attrOutcome, outcome),
	)
	if inst.durationHist != nil {
		inst.durationHist.Record(recCtx, durSeconds, opt)
	}
	if inst.runsCounter != nil {
		inst.runsCounter.Add(recCtx, 1, opt)
	}
}

func (p *periodicMetricsRecorder) recordDispatched(
	ctx context.Context,
	periodicID string,
	kind PeriodicKind,
	trigger string,
	count int64,
) {
	if p == nil || ctx == nil || count <= 0 {
		return
	}
	inst := p.instruments()
	if inst.dispatchedCounter == nil {
		return
	}
	inst.dispatchedCounter.Add(
		context.WithoutCancel(ctx),
		count,
		metric.WithAttributes(
			attribute.String(attrPeriodicID, periodicID),
			attribute.String(attrPeriodicKind, string(kind)),
			attribute.String(attrTrigger, trigger),
		),
	)
}

func (p *periodicMetricsRecorder) recordCleanup(
	ctx context.Context,
	cleanupID string,
	deleted int64,
	budgetHit bool,
) {
	if p == nil || ctx == nil {
		return
	}
	inst := p.instruments()
	recCtx := context.WithoutCancel(ctx)
	opt := metric.WithAttributes(attribute.String(attrCleanupID, cleanupID))
	if inst.cleanupDeleted != nil && deleted > 0 {
		inst.cleanupDeleted.Add(recCtx, deleted, opt)
	}
	if inst.cleanupBudgetHit != nil && budgetHit {
		inst.cleanupBudgetHit.Add(recCtx, 1, opt)
	}
}

func (p *periodicMetricsRecorder) instruments() periodicInstruments {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.initialized {
		p.initLocked()
	}
	return p.inst
}

func (p *periodicMetricsRecorder) initLocked() {
	mp := p.mp
	if mp == nil {
		mp = otel.GetMeterProvider()
	}
	meter := mp.Meter(jobsInstrumentationName)
	p.initExecutionInstrumentsLocked(meter)
	p.initCleanupInstrumentsLocked(meter)
	p.initialized = true
}

func (p *periodicMetricsRecorder) initExecutionInstrumentsLocked(meter metric.Meter) {
	var err error
	if p.inst.durationHist, err = meter.Float64Histogram(
		metricPeriodicDuration,
		metric.WithUnit(metricUnitSeconds),
		metric.WithDescription("Duration of periodic job execution in seconds."),
	); err != nil {
		otel.Handle(fmt.Errorf("jobs: create periodic duration histogram: %w", err))
	}
	if p.inst.runsCounter, err = meter.Int64Counter(
		metricPeriodicRuns,
		metric.WithUnit(metricUnitRun),
		metric.WithDescription("Count of periodic job executions by kind and outcome."),
	); err != nil {
		otel.Handle(fmt.Errorf("jobs: create periodic runs counter: %w", err))
	}
	if p.inst.dispatchedCounter, err = meter.Int64Counter(
		metricPeriodicDispatched,
		metric.WithUnit(metricUnitJob),
		metric.WithDescription("Count of periodic jobs committed by the durable periodic scheduler."),
	); err != nil {
		otel.Handle(fmt.Errorf("jobs: create periodic dispatched counter: %w", err))
	}
}

func (p *periodicMetricsRecorder) initCleanupInstrumentsLocked(meter metric.Meter) {
	var err error
	if p.inst.cleanupDeleted, err = meter.Int64Counter(
		metricCleanupDeleted,
		metric.WithUnit(metricUnitRow),
		metric.WithDescription("Count of expired rows deleted by periodic cleanup tasks."),
	); err != nil {
		otel.Handle(fmt.Errorf("jobs: create cleanup deleted counter: %w", err))
	}
	if p.inst.cleanupBudgetHit, err = meter.Int64Counter(
		metricCleanupBudgetHit,
		metric.WithUnit(metricUnitHit),
		metric.WithDescription("Count of periodic cleanup runs that hit MaxBatches budget."),
	); err != nil {
		otel.Handle(fmt.Errorf("jobs: create cleanup budget_hit counter: %w", err))
	}
}
