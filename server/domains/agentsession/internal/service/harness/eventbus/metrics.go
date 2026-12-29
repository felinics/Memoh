package eventbus

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
)

const meterName = "github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/eventbus"

type counter struct{ metric.Int64Counter }

type busMetrics struct {
	registrations, occurrences, completions, immediatePush, timeoutChecks counter
}

type workerMetrics struct {
	sweeps, listeners, gcRuns, gcDeleted counter
}

type relayMetrics struct {
	sweeps, intents counter
}

func meter(provider metric.MeterProvider) metric.Meter {
	if provider == nil {
		provider = noop.NewMeterProvider()
	}
	return provider.Meter(meterName)
}

func newCounter(m metric.Meter, name string) counter {
	c, _ := m.Int64Counter("agentsession.eventbus." + name)
	return counter{c}
}

func newBusMetrics(provider metric.MeterProvider) *busMetrics {
	m := meter(provider)
	return &busMetrics{
		registrations: newCounter(m, "registrations"),
		occurrences:   newCounter(m, "occurrences"),
		completions:   newCounter(m, "completions"),
		immediatePush: newCounter(m, "immediate_deliveries"),
		timeoutChecks: newCounter(m, "timeout_inspections"),
	}
}

func newWorkerMetrics(provider metric.MeterProvider) *workerMetrics {
	m := meter(provider)
	return &workerMetrics{
		sweeps:    newCounter(m, "delivery_sweeps"),
		listeners: newCounter(m, "delivery_listeners"),
		gcRuns:    newCounter(m, "gc_runs"),
		gcDeleted: newCounter(m, "gc_reclaimed_events"),
	}
}

func newRelayMetrics(provider metric.MeterProvider) *relayMetrics {
	m := meter(provider)
	return &relayMetrics{sweeps: newCounter(m, "completion_relay_sweeps"), intents: newCounter(m, "completion_relay_intents")}
}

func (c counter) add(ctx context.Context, outcome string, n int64) {
	if n > 0 {
		c.Add(ctx, n, metric.WithAttributes(attribute.String("outcome", outcome)))
	}
}

func (m *busMetrics) recordOccur(ctx context.Context, duplicate bool) {
	outcome := "fresh"
	if duplicate {
		outcome = "duplicate"
	}
	m.occurrences.add(ctx, outcome, 1)
}

func (m *busMetrics) recordCompletionOp(ctx context.Context, op string) {
	m.completions.Add(ctx, 1, metric.WithAttributes(attribute.String("op", op)))
}

func (m *workerMetrics) recordDelivery(ctx context.Context, rep DeliverySweepReport, err error) {
	failures := rep.PrimaryCheckErrors + rep.ListenerUpdateErrors + rep.OccurredDeliveryErrors
	m.sweeps.add(ctx, maintenanceOutcome(err, rep.Scanned, failures, rep.PausedAtCursor), 1)
	m.listeners.add(ctx, "occurred_delivered", int64(rep.OccurredDelivered))
	m.listeners.add(ctx, "occurred_conflict", int64(rep.OccurredConflicts))
	m.listeners.add(ctx, "occurred_delivery_error", int64(rep.OccurredDeliveryErrors))
	m.listeners.add(ctx, "occurred_cleaned", int64(rep.OccurredCleaned))
	m.listeners.add(ctx, "pending_orphan_cleaned", int64(rep.PendingOrphansCleaned))
	m.listeners.add(ctx, "primary_check_error", int64(rep.PrimaryCheckErrors))
	m.listeners.add(ctx, "listener_update_error", int64(rep.ListenerUpdateErrors))
}

func maintenanceOutcome(err error, scanned, failures int, paused bool) string {
	if paused && err == nil && failures == 0 {
		return "yielded"
	}
	return sweepOutcome(err, scanned, failures)
}

func sweepOutcome(err error, scanned, failures int) string {
	if err != nil && scanned == 0 {
		return outcomeError
	}
	if err != nil || failures > 0 {
		return outcomePartial
	}
	return outcomeOK
}
