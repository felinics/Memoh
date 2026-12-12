package ports

import (
	"context"

	"github.com/felinics/memoh/v2/server/domains/notifications/public"
)

// Canonical preference mutation action labels for telemetry.
const (
	PreferenceActionSet   = "set"
	PreferenceActionReset = "reset"
)

// MetricsRecorder records personal inbox and preference counters without exposing OTel SDK types to services.
type MetricsRecorder interface {
	RecordInboxItem(ctx context.Context, category public.Category, outcome public.CreateInboxOutcome)
	RecordPreferenceMutation(ctx context.Context, action string, channel public.Channel)
}

// NopMetricsRecorder discards all metric observations when telemetry is unwired.
type NopMetricsRecorder struct{}

// RecordInboxItem is a no-op.
func (NopMetricsRecorder) RecordInboxItem(context.Context, public.Category, public.CreateInboxOutcome) {
}

// RecordPreferenceMutation is a no-op.
func (NopMetricsRecorder) RecordPreferenceMutation(context.Context, string, public.Channel) {}
