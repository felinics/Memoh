package watchdog

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
)

const meterName = "github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/watchdog"

type metrics struct {
	sweeps         metric.Int64Counter
	entries        metric.Int64Counter
	wakeupFailures metric.Int64Counter
}

func newMetrics(provider metric.MeterProvider) *metrics {
	if provider == nil {
		provider = noop.NewMeterProvider()
	}
	meter := provider.Meter(meterName)
	sweeps, _ := meter.Int64Counter(
		"agentsession.watchdog.sweeps",
		metric.WithDescription("Total Redis recovery index sweeps executed by the liveness watchdog."),
	)
	entries, _ := meter.Int64Counter(
		"agentsession.watchdog.entries",
		metric.WithDescription("Due recovery entries processed by outcome."),
	)
	wakeupFailures, _ := meter.Int64Counter(
		"agentsession.watchdog.wakeup_failures",
		metric.WithDescription("Watchdog wakeup enqueue failures split by transient versus permanent classification."),
	)
	return &metrics{
		sweeps:         sweeps,
		entries:        entries,
		wakeupFailures: wakeupFailures,
	}
}

func (m *metrics) recordSweep(ctx context.Context, outcome string) {
	m.sweeps.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome)))
}

func (m *metrics) recordEntry(ctx context.Context, outcome string) {
	m.entries.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome)))
}

func (m *metrics) recordWakeupFailure(ctx context.Context, permanent bool) {
	class := "transient"
	if permanent {
		class = "permanent"
	}
	m.wakeupFailures.Add(ctx, 1, metric.WithAttributes(attribute.String("error_class", class)))
}
