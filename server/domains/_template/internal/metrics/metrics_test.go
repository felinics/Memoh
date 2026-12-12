package metrics_test

import (
	"testing"

	"github.com/felinics/memoh/v2/server/domains/_template/internal/metrics"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

func TestRecorderRecordsItemCreatedCounter(t *testing.T) {
	t.Parallel()

	prov := telemetrytest.NewProviders(t)

	rec := metrics.New(metrics.Options{
		MeterProvider: prov.MeterProvider,
	})

	rec.RecordItemCreated(t.Context())
	if got := prov.CounterInt64(t, "template.items.created"); got != 1 {
		t.Fatalf("template.items.created = %d, want 1", got)
	}
}
