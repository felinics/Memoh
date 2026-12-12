// Package telemetrytest provides in-memory OpenTelemetry providers, error-tracking sinks,
// and structured log capture handlers for deterministic unit and integration tests.
package telemetrytest

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// Providers bundles in-memory OpenTelemetry metric and trace SDK providers for deterministic testing.
type Providers struct {
	// MeterProvider is the SDK meter provider wired to MetricReader.
	MeterProvider *sdkmetric.MeterProvider
	// TracerProvider is the SDK tracer provider exporting spans synchronously to SpanExporter.
	TracerProvider *sdktrace.TracerProvider
	// MetricReader collects recorded metrics on demand without background periodic export.
	MetricReader *sdkmetric.ManualReader
	// SpanExporter stores ended spans in memory for test inspection.
	SpanExporter *tracetest.InMemoryExporter
}

// NewProviders creates in-memory OpenTelemetry metric and trace providers and registers tb.Cleanup
// hooks to shut both providers down using context.WithoutCancel(tb.Context()).
func NewProviders(tb testing.TB) *Providers {
	tb.Helper()

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))

	tb.Cleanup(func() {
		ctx := context.WithoutCancel(tb.Context())
		_ = tp.Shutdown(ctx)
		_ = mp.Shutdown(ctx)
	})

	return &Providers{
		MeterProvider:  mp,
		TracerProvider: tp,
		MetricReader:   reader,
		SpanExporter:   exp,
	}
}

// InstallGlobal replaces the global OpenTelemetry TracerProvider and MeterProvider with p's providers
// and restores the previous global providers in tb.Cleanup.
func (p *Providers) InstallGlobal(tb testing.TB) {
	tb.Helper()
	if p == nil {
		tb.Fatal("telemetrytest: InstallGlobal called on nil Providers")
	}

	prevTP := otel.GetTracerProvider()
	prevMP := otel.GetMeterProvider()
	if p.TracerProvider != nil {
		otel.SetTracerProvider(p.TracerProvider)
	}
	if p.MeterProvider != nil {
		otel.SetMeterProvider(p.MeterProvider)
	}

	tb.Cleanup(func() {
		if p.TracerProvider != nil {
			otel.SetTracerProvider(prevTP)
		}
		if p.MeterProvider != nil {
			otel.SetMeterProvider(prevMP)
		}
	})
}

// CollectMetrics collects a snapshot of all recorded metrics from MetricReader.
func (p *Providers) CollectMetrics(tb testing.TB) metricdata.ResourceMetrics {
	tb.Helper()
	if p == nil || p.MetricReader == nil {
		tb.Fatal("telemetrytest: CollectMetrics requires non-nil Providers and MetricReader")
	}

	var rm metricdata.ResourceMetrics
	if err := p.MetricReader.Collect(tb.Context(), &rm); err != nil {
		tb.Fatalf("telemetrytest: collect metrics: %v", err)
	}
	return rm
}

// FindMetric collects metrics and returns the first metricdata.Metrics with the given instrument name.
func (p *Providers) FindMetric(tb testing.TB, name string) (metricdata.Metrics, bool) {
	tb.Helper()

	rm := p.CollectMetrics(tb)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == name {
				return m, true
			}
		}
	}
	return metricdata.Metrics{}, false
}

// HasMetric reports whether any collected scope contains a metric with the given instrument name.
func (p *Providers) HasMetric(tb testing.TB, name string) bool {
	tb.Helper()
	_, ok := p.FindMetric(tb, name)
	return ok
}

// CounterInt64 sums all Sum[int64] datapoints for metric name whose attributes contain every entry in attrs.
// If no attrs are supplied, all datapoints for name are summed. It returns 0 if name is not present.
func (p *Providers) CounterInt64(tb testing.TB, name string, attrs ...attribute.KeyValue) int64 {
	tb.Helper()

	var total int64
	p.forEachMetricNamed(tb, name, func(m metricdata.Metrics) {
		tb.Helper()
		sum, ok := m.Data.(metricdata.Sum[int64])
		if !ok {
			tb.Fatalf("telemetrytest: metric %q has aggregation %T, want metricdata.Sum[int64]", name, m.Data)
		}
		for _, dp := range sum.DataPoints {
			if attrsMatch(dp.Attributes, attrs) {
				total += dp.Value
			}
		}
	})
	return total
}

// GaugeInt64 sums all Gauge[int64] datapoints for metric name whose attributes contain every entry in attrs.
// If no attrs are supplied, all datapoints for name are summed. It returns 0 if name is not present.
func (p *Providers) GaugeInt64(tb testing.TB, name string, attrs ...attribute.KeyValue) int64 {
	tb.Helper()

	var total int64
	p.forEachMetricNamed(tb, name, func(m metricdata.Metrics) {
		tb.Helper()
		gauge, ok := m.Data.(metricdata.Gauge[int64])
		if !ok {
			tb.Fatalf("telemetrytest: metric %q has aggregation %T, want metricdata.Gauge[int64]", name, m.Data)
		}
		for _, dp := range gauge.DataPoints {
			if attrsMatch(dp.Attributes, attrs) {
				total += dp.Value
			}
		}
	})
	return total
}

// GaugeFloat64 sums all Gauge[float64] datapoints for metric name whose attributes contain every entry in attrs.
// If no attrs are supplied, all datapoints for name are summed. It returns 0 if name is not present.
func (p *Providers) GaugeFloat64(tb testing.TB, name string, attrs ...attribute.KeyValue) float64 {
	tb.Helper()

	var total float64
	p.forEachMetricNamed(tb, name, func(m metricdata.Metrics) {
		tb.Helper()
		gauge, ok := m.Data.(metricdata.Gauge[float64])
		if !ok {
			tb.Fatalf("telemetrytest: metric %q has aggregation %T, want metricdata.Gauge[float64]", name, m.Data)
		}
		for _, dp := range gauge.DataPoints {
			if attrsMatch(dp.Attributes, attrs) {
				total += dp.Value
			}
		}
	})
	return total
}

// HistogramCount sums observation counts across all Histogram[float64] or Histogram[int64] datapoints
// for metric name whose attributes contain every entry in attrs. If no attrs are supplied, all datapoints
// for name are summed. It returns 0 if name is not present.
func (p *Providers) HistogramCount(tb testing.TB, name string, attrs ...attribute.KeyValue) uint64 {
	tb.Helper()

	var total uint64
	p.forEachMetricNamed(tb, name, func(m metricdata.Metrics) {
		tb.Helper()
		switch hist := m.Data.(type) {
		case metricdata.Histogram[float64]:
			for _, dp := range hist.DataPoints {
				if attrsMatch(dp.Attributes, attrs) {
					total += dp.Count
				}
			}
		case metricdata.Histogram[int64]:
			for _, dp := range hist.DataPoints {
				if attrsMatch(dp.Attributes, attrs) {
					total += dp.Count
				}
			}
		default:
			tb.Fatalf("telemetrytest: metric %q has aggregation %T, want metricdata.Histogram[float64] or metricdata.Histogram[int64]", name, m.Data)
		}
	})
	return total
}

// Spans returns a snapshot of all spans exported to SpanExporter since creation or the last ResetSpans call.
func (p *Providers) Spans() tracetest.SpanStubs {
	if p == nil || p.SpanExporter == nil {
		return nil
	}
	return p.SpanExporter.GetSpans()
}

// ResetSpans clears all spans currently stored in SpanExporter.
func (p *Providers) ResetSpans() {
	if p == nil || p.SpanExporter == nil {
		return
	}
	p.SpanExporter.Reset()
}

func (p *Providers) forEachMetricNamed(tb testing.TB, name string, fn func(metricdata.Metrics)) {
	tb.Helper()

	rm := p.CollectMetrics(tb)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == name {
				fn(m)
			}
		}
	}
}

func attrsMatch(set attribute.Set, want []attribute.KeyValue) bool {
	for _, kv := range want {
		got, ok := set.Value(kv.Key)
		if !ok || got != kv.Value {
			return false
		}
	}
	return true
}
