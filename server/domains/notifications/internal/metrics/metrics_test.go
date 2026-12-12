package metrics_test

import (
	"testing"

	"go.opentelemetry.io/otel/attribute"

	"github.com/felinics/memoh/v2/server/domains/notifications/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/notifications/public"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

func TestRecorderSynchronousCounters(t *testing.T) {
	t.Parallel()

	prov := telemetrytest.NewProviders(t)
	rec := metrics.New(metrics.Options{
		MeterProvider: prov.MeterProvider,
	})

	ctx := t.Context()
	rec.RecordInboxItem(ctx, public.CategorySecurity, public.InboxOutcomeCreated)
	rec.RecordInboxItem(ctx, public.CategoryAccount, public.InboxOutcomeDeduplicated)
	rec.RecordInboxItem(ctx, public.CategoryAccount, public.InboxOutcomeSkippedByPreference)
	rec.RecordPreferenceMutation(ctx, ports.PreferenceActionSet, public.ChannelInApp)
	rec.RecordPreferenceMutation(ctx, ports.PreferenceActionReset, public.ChannelInApp)

	if val := prov.CounterInt64(t, "notifications.inbox.items",
		attribute.String("category", "SECURITY"),
		attribute.String("outcome", "created"),
	); val != 1 {
		t.Fatalf("notifications.inbox.items SECURITY/created = %d, want 1", val)
	}
	if val := prov.CounterInt64(t, "notifications.inbox.items",
		attribute.String("category", "ACCOUNT"),
		attribute.String("outcome", "skipped_by_preference"),
	); val != 1 {
		t.Fatalf("notifications.inbox.items ACCOUNT/skipped_by_preference = %d, want 1", val)
	}
	if val := prov.CounterInt64(t, "notifications.preferences.mutations",
		attribute.String("action", "set"),
		attribute.String("channel", "in_app"),
	); val != 1 {
		t.Fatalf("notifications.preferences.mutations set/in_app = %d, want 1", val)
	}
	if val := prov.CounterInt64(t, "notifications.preferences.mutations",
		attribute.String("action", "reset"),
		attribute.String("channel", "in_app"),
	); val != 1 {
		t.Fatalf("notifications.preferences.mutations reset/in_app = %d, want 1", val)
	}
}
