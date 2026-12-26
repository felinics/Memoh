package bootstrap_test

import (
	"slices"
	"testing"

	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

func TestTelemetryOptionsBindOSSDomainLatencyBuckets(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	opts := append([]telemetry.SetupOption{telemetry.WithMetricReader(reader)}, bootstrap.TelemetryOptions()...)
	rt, err := telemetry.Setup(t.Context(), telemetry.DefaultConfig("memoh-oss"), opts...)
	if err != nil {
		t.Fatalf("telemetry.Setup: %v", err)
	}
	defer func() { _ = rt.Shutdown(t.Context()) }()

	meter := otel.Meter("oss-bootstrap-test")
	wantInstruments := []string{
		"agentsession.worker.turns.duration",
		"agentsession.worker.drain.duration",
		"iam.oauth.provider.duration",
		"iam.access_resolve.duration",
		"notifications.provider.send.duration",
	}
	for _, name := range wantInstruments {
		h, hErr := meter.Float64Histogram(name)
		if hErr != nil {
			t.Fatalf("create histogram %s: %v", name, hErr)
		}
		h.Record(t.Context(), 1.5)
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	seen := make(map[string]bool, len(wantInstruments))
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if !slices.Contains(wantInstruments, m.Name) {
				continue
			}
			histData, ok := m.Data.(metricdata.Histogram[float64])
			if !ok || len(histData.DataPoints) == 0 {
				t.Fatalf("expected histogram data for %s, got %T", m.Name, m.Data)
			}
			if !slices.Equal(histData.DataPoints[0].Bounds, telemetry.ExtendedLatencyBuckets) {
				t.Fatalf("%s bounds = %v, want %v", m.Name, histData.DataPoints[0].Bounds, telemetry.ExtendedLatencyBuckets)
			}
			seen[m.Name] = true
		}
	}
	for _, name := range wantInstruments {
		if !seen[name] {
			t.Fatalf("expected %s histogram to be recorded", name)
		}
	}
}
