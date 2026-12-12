// Package metrics owns synchronous OpenTelemetry instrument registration for the template domain.
package metrics

import (
	"context"
	"log/slog"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"

	"github.com/felinics/memoh/v2/server/domains/_template/internal/ports"
)

const (
	telemetryScope     = "memoh.template"
	metricItemsCreated = "template.items.created"
)

var _ ports.MetricsRecorder = (*Recorder)(nil)

// Options configures OpenTelemetry metrics for the template domain.
type Options struct {
	MeterProvider metric.MeterProvider
	Logger        *slog.Logger
}

// Recorder owns template domain synchronous OpenTelemetry instruments.
type Recorder struct {
	itemsCreated metric.Int64Counter
}

// New constructs a Recorder and registers template OpenTelemetry counters.
func New(opts Options) *Recorder {
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	mp := opts.MeterProvider
	if mp == nil {
		mp = otel.GetMeterProvider()
	}
	meter := mp.Meter(telemetryScope)

	createdCounter, err := meter.Int64Counter(
		metricItemsCreated,
		metric.WithDescription("Total template items created."),
	)
	if err != nil {
		logger.Warn("template_metric_init_failed", slog.String("metric", metricItemsCreated), slog.String("error", err.Error()))
	}

	return &Recorder{
		itemsCreated: createdCounter,
	}
}

// RecordItemCreated increments the template item creation counter.
func (r *Recorder) RecordItemCreated(ctx context.Context) {
	if r == nil || r.itemsCreated == nil {
		return
	}
	r.itemsCreated.Add(ctx, 1)
}
