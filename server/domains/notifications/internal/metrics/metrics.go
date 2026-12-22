// Package metrics registers OpenTelemetry counters for the OSS personal inbox and 4NF preferences domain.
package metrics

import (
	"context"
	"log/slog"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/felinics/memoh/v2/server/domains/notifications/public"
)

// Canonical preference mutation action labels for telemetry.
const (
	PreferenceActionSet   = "set"
	PreferenceActionReset = "reset"

	notifMeterName            = "github.com/felinics/memoh/v2/server/domains/notifications"
	metricInboxItems          = "notifications.inbox.items"
	metricPreferenceMutations = "notifications.preferences.mutations"
	metricAttrCategory        = "category"
	metricAttrOutcome         = "outcome"
	metricAttrAction          = "action"
	metricAttrChannel         = "channel"
	metricLabelUnspecified    = "unspecified"
)

// Options configures OpenTelemetry instrumentation for OSS personal inbox notifications.
type Options struct {
	MeterProvider metric.MeterProvider
	Logger        *slog.Logger
}

// Recorder records synchronous OpenTelemetry counters for personal inbox and preference operations.
type Recorder struct {
	inboxItems    metric.Int64Counter
	prefMutations metric.Int64Counter
}

// New constructs a notifications metrics Recorder.
func New(opts Options) *Recorder {
	mp := opts.MeterProvider
	if mp == nil {
		mp = otel.GetMeterProvider()
	}
	meter := mp.Meter(notifMeterName)
	r := &Recorder{}
	r.initInstruments(meter, opts.Logger)
	return r
}

// RecordInboxItem increments notifications.inbox.items by category and outcome.
func (r *Recorder) RecordInboxItem(ctx context.Context, category public.Category, outcome public.CreateInboxOutcome) {
	if r == nil || r.inboxItems == nil {
		return
	}
	r.inboxItems.Add(ctx, 1, metric.WithAttributes(
		attribute.String(metricAttrCategory, normalizeLabel(string(category))),
		attribute.String(metricAttrOutcome, strings.ToLower(normalizeLabel(string(outcome)))),
	))
}

// RecordPreferenceMutation increments notifications.preferences.mutations by action and channel.
func (r *Recorder) RecordPreferenceMutation(ctx context.Context, action string, channel public.Channel) {
	if r == nil || r.prefMutations == nil {
		return
	}
	r.prefMutations.Add(ctx, 1, metric.WithAttributes(
		attribute.String(metricAttrAction, strings.ToLower(normalizeLabel(action))),
		attribute.String(metricAttrChannel, strings.ToLower(normalizeLabel(string(channel)))),
	))
}

func (r *Recorder) initInstruments(meter metric.Meter, logger *slog.Logger) {
	var err error
	r.inboxItems, err = meter.Int64Counter(
		metricInboxItems,
		metric.WithUnit("{item}"),
		metric.WithDescription("Count of personal inbox item write outcomes by category and outcome."),
	)
	logMetricErr(logger, metricInboxItems, err)

	r.prefMutations, err = meter.Int64Counter(
		metricPreferenceMutations,
		metric.WithUnit("{mutation}"),
		metric.WithDescription("Count of 4NF notification preference mutations by action and channel."),
	)
	logMetricErr(logger, metricPreferenceMutations, err)
}

func normalizeLabel(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return metricLabelUnspecified
	}
	return trimmed
}

func logMetricErr(logger *slog.Logger, instrument string, err error) {
	if err != nil && logger != nil {
		logger.Warn("notifications_metric_init_failed", slog.String("instrument", instrument), slog.String("error", err.Error()))
	}
}
