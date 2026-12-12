package metrics

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"

	"github.com/felinics/memoh/v2/server/domains/site/internal/ports"
)

const (
	scopeName          = "github.com/felinics/memoh/v2/server/domains/site"
	metricMetaRequests = "site.meta.requests"
	unitRequest        = "{request}"
)

var _ ports.Metrics = (*Recorder)(nil)

// Recorder records low-cardinality OpenTelemetry counters for site metadata discovery.
type Recorder struct {
	metaRequests metric.Int64Counter
}

// NewRecorder constructs a Recorder backed by mp (defaulting to the global MeterProvider when nil).
func NewRecorder(mp metric.MeterProvider) *Recorder {
	if mp == nil {
		mp = otel.GetMeterProvider()
	}
	cnt, err := mp.Meter(scopeName).Int64Counter(
		metricMetaRequests,
		metric.WithUnit(unitRequest),
		metric.WithDescription("Count of public SiteService.GetSiteMeta requests."),
	)
	if err != nil {
		otel.Handle(err)
		return &Recorder{}
	}
	return &Recorder{metaRequests: cnt}
}

// RecordGetMeta increments the site.meta.requests counter.
func (r *Recorder) RecordGetMeta(ctx context.Context) {
	if r == nil || r.metaRequests == nil || ctx == nil {
		return
	}
	r.metaRequests.Add(ctx, 1)
}
