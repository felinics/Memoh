package metrics_test

import (
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/metrics"
)

func TestRecorderInstrumentsUnitsCardinalityAndClose(t *testing.T) {
	t.Parallel()

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(t.Context()) })

	rec := metrics.New(mp, nil)

	var active atomic.Int64
	var draining atomic.Bool
	var callbacks atomic.Int64
	active.Store(3)

	if err := rec.RegisterWorker(func() metrics.WorkerSnapshot {
		callbacks.Add(1)
		return metrics.WorkerSnapshot{
			ActiveTurns: int(active.Load()),
			MaxTurns:    16,
			Draining:    draining.Load(),
		}
	}); err != nil {
		t.Fatalf("RegisterWorker: %v", err)
	}

	ctx := t.Context()
	rec.RecordSlotSaturated(ctx, metrics.SaturationSourceRiver)
	rec.RecordSlotSaturated(ctx, metrics.SaturationSourceRiver)
	rec.RecordSlotSaturated(ctx, metrics.SaturationSourceNudge)

	turnOutcomes := []metrics.TurnOutcome{
		metrics.TurnOutcomeCompleted,
		metrics.TurnOutcomeCancelled,
		metrics.TurnOutcomeFailed,
		metrics.TurnOutcomeInterrupted,
		metrics.TurnOutcomeHandoff,
		metrics.TurnOutcomePanicked,
	}
	for i, outcome := range turnOutcomes {
		rec.RecordTurn(ctx, outcome, time.Duration(i+1)*100*time.Millisecond)
	}

	drainOutcomes := []metrics.DrainOutcome{
		metrics.DrainOutcomeDrained,
		metrics.DrainOutcomeHandedOff,
		metrics.DrainOutcomeTimeout,
	}
	for i, outcome := range drainOutcomes {
		rec.RecordDrain(ctx, outcome, time.Duration(i+1)*time.Second)
	}

	byName := collectScopeMetrics(t, reader)
	wantUnits := map[string]string{
		metrics.MetricWorkerTurnsActive:    "{turn}",
		metrics.MetricWorkerTurnsLimit:     "{turn}",
		metrics.MetricWorkerDraining:       "{state}",
		metrics.MetricWorkerSlotsSaturated: "{event}",
		metrics.MetricWorkerTurnsOutcomes:  "{turn}",
		metrics.MetricWorkerTurnsDuration:  "s",
		metrics.MetricWorkerDrainDuration:  "s",
	}
	if len(byName) != len(wantUnits) {
		t.Fatalf("exported %d metrics, want exactly %d: %v", len(byName), len(wantUnits), mapKeys(byName))
	}
	for name, wantUnit := range wantUnits {
		m, ok := byName[name]
		if !ok {
			t.Fatalf("missing metric %q", name)
		}
		if m.Unit != wantUnit {
			t.Errorf("%s unit = %q, want %q", name, m.Unit, wantUnit)
		}
	}

	assertIntGaugeNoAttrs(t, byName[metrics.MetricWorkerTurnsActive], 3)
	assertIntGaugeNoAttrs(t, byName[metrics.MetricWorkerTurnsLimit], 16)
	assertIntGaugeNoAttrs(t, byName[metrics.MetricWorkerDraining], 0)

	assertIntCounterByAttr(t, byName[metrics.MetricWorkerSlotsSaturated], "source", map[string]int64{
		string(metrics.SaturationSourceRiver): 2,
		string(metrics.SaturationSourceNudge): 1,
	})
	assertIntCounterByAttr(t, byName[metrics.MetricWorkerTurnsOutcomes], "outcome", map[string]int64{
		string(metrics.TurnOutcomeCompleted):   1,
		string(metrics.TurnOutcomeCancelled):   1,
		string(metrics.TurnOutcomeFailed):      1,
		string(metrics.TurnOutcomeInterrupted): 1,
		string(metrics.TurnOutcomeHandoff):     1,
		string(metrics.TurnOutcomePanicked):    1,
	})
	assertFloatHistogramByAttr(t, byName[metrics.MetricWorkerTurnsDuration], "outcome", map[string]uint64{
		string(metrics.TurnOutcomeCompleted):   1,
		string(metrics.TurnOutcomeCancelled):   1,
		string(metrics.TurnOutcomeFailed):      1,
		string(metrics.TurnOutcomeInterrupted): 1,
		string(metrics.TurnOutcomeHandoff):     1,
		string(metrics.TurnOutcomePanicked):    1,
	})
	assertFloatHistogramByAttr(t, byName[metrics.MetricWorkerDrainDuration], "outcome", map[string]uint64{
		string(metrics.DrainOutcomeDrained):   1,
		string(metrics.DrainOutcomeHandedOff): 1,
		string(metrics.DrainOutcomeTimeout):   1,
	})

	// Live gauge updates reflect current state without locks on hot paths.
	active.Store(1)
	draining.Store(true)
	byName = collectScopeMetrics(t, reader)
	assertIntGaugeNoAttrs(t, byName[metrics.MetricWorkerTurnsActive], 1)
	assertIntGaugeNoAttrs(t, byName[metrics.MetricWorkerDraining], 1)

	// Close unregisters observable callbacks idempotently and blocks re-registration.
	callsBeforeClose := callbacks.Load()
	if err := rec.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := rec.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if err := rec.RegisterWorker(func() metrics.WorkerSnapshot {
		callbacks.Add(1)
		return metrics.WorkerSnapshot{ActiveTurns: 99, MaxTurns: 99, Draining: true}
	}); err != nil {
		t.Fatalf("RegisterWorker after Close: %v", err)
	}

	afterClose := collectScopeMetrics(t, reader)
	if callbacks.Load() != callsBeforeClose {
		t.Fatalf("observable callback invoked after Close: before=%d after=%d", callsBeforeClose, callbacks.Load())
	}
	for _, gaugeName := range []string{
		metrics.MetricWorkerTurnsActive,
		metrics.MetricWorkerTurnsLimit,
		metrics.MetricWorkerDraining,
	} {
		if _, stillPresent := afterClose[gaugeName]; stillPresent {
			t.Errorf("gauge %q still emitted observations after Close", gaugeName)
		}
	}

	// Nil receiver operations must remain safe no-ops.
	var nilRec *metrics.Recorder
	nilRec.RecordSlotSaturated(ctx, metrics.SaturationSourceRiver)
	nilRec.RecordTurn(ctx, metrics.TurnOutcomeCompleted, time.Second)
	nilRec.RecordDrain(ctx, metrics.DrainOutcomeDrained, time.Second)
	if err := nilRec.RegisterWorker(func() metrics.WorkerSnapshot { return metrics.WorkerSnapshot{} }); err != nil {
		t.Fatalf("nil RegisterWorker: %v", err)
	}
	if err := nilRec.Close(); err != nil {
		t.Fatalf("nil Close: %v", err)
	}
}

func collectScopeMetrics(t *testing.T, reader *sdkmetric.ManualReader) map[string]metricdata.Metrics {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	out := make(map[string]metricdata.Metrics)
	for _, sm := range rm.ScopeMetrics {
		if sm.Scope.Name != metrics.MeterScope {
			continue
		}
		for _, m := range sm.Metrics {
			out[m.Name] = m
		}
	}
	return out
}

func assertIntGaugeNoAttrs(t *testing.T, m metricdata.Metrics, want int64) {
	t.Helper()
	g, ok := m.Data.(metricdata.Gauge[int64])
	if !ok || len(g.DataPoints) != 1 {
		t.Fatalf("%s: expected 1 Int64 gauge data point, got %T (%+v)", m.Name, m.Data, m.Data)
	}
	if g.DataPoints[0].Attributes.Len() != 0 {
		t.Fatalf("%s: expected zero attributes, got %v", m.Name, g.DataPoints[0].Attributes)
	}
	if g.DataPoints[0].Value != want {
		t.Errorf("%s = %d, want %d", m.Name, g.DataPoints[0].Value, want)
	}
}

func assertIntCounterByAttr(t *testing.T, m metricdata.Metrics, attrKey string, want map[string]int64) {
	t.Helper()
	sum, ok := m.Data.(metricdata.Sum[int64])
	if !ok {
		t.Fatalf("%s: expected Int64 Sum, got %T", m.Name, m.Data)
	}
	got := make(map[string]int64, len(sum.DataPoints))
	for _, dp := range sum.DataPoints {
		got[requireSingleAttr(t, m.Name, dp.Attributes, attrKey)] = dp.Value
	}
	if len(got) != len(want) {
		t.Fatalf("%s data points = %v, want %v", m.Name, got, want)
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s[%s=%q] = %d, want %d", m.Name, attrKey, k, got[k], w)
		}
	}
}

func assertFloatHistogramByAttr(t *testing.T, m metricdata.Metrics, attrKey string, wantCounts map[string]uint64) {
	t.Helper()
	hist, ok := m.Data.(metricdata.Histogram[float64])
	if !ok {
		t.Fatalf("%s: expected Float64 Histogram, got %T", m.Name, m.Data)
	}
	got := make(map[string]uint64, len(hist.DataPoints))
	for _, dp := range hist.DataPoints {
		got[requireSingleAttr(t, m.Name, dp.Attributes, attrKey)] = dp.Count
	}
	if len(got) != len(wantCounts) {
		t.Fatalf("%s histogram points = %v, want %v", m.Name, got, wantCounts)
	}
	for k, w := range wantCounts {
		if got[k] != w {
			t.Errorf("%s[%s=%q] count = %d, want %d", m.Name, attrKey, k, got[k], w)
		}
	}
}

func requireSingleAttr(t *testing.T, metricName string, set attribute.Set, wantKey string) string {
	t.Helper()
	if set.Len() != 1 {
		t.Fatalf("%s: expected exactly 1 attribute (%q), got %v", metricName, wantKey, set)
	}
	val, ok := set.Value(attribute.Key(wantKey))
	if !ok {
		t.Fatalf("%s: missing expected attribute %q in %v", metricName, wantKey, set)
	}
	return val.AsString()
}

func mapKeys(m map[string]metricdata.Metrics) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
