package metrics_test

import (
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

func TestRecorderInstrumentsRecordCountersAndHistograms(t *testing.T) {
	t.Parallel()

	prov := telemetrytest.NewProviders(t)

	rec := metrics.New(prov.MeterProvider, nil)

	ctx := t.Context()
	rec.RecordAuthEvent(ctx, "iam.session.authenticated", metrics.OutcomeSuccess)
	rec.RecordRateLimit(ctx, "iam:otp.send:ip", metrics.OutcomeRateLimited)
	rec.RecordTenantLifecycle(ctx, "create", metrics.OutcomeSuccess)
	rec.RecordAuthnResult(ctx, metrics.AuthnMethodEmailOTP, public.AuthOutcomeAuthenticated, nil)
	rec.RecordDevicePollAttempt(ctx, domain.PollActionPending, nil)
	rec.RecordAccessResolve(ctx, "session", metrics.AccessOutcomeAllowed, "miss", 5*time.Millisecond)
	rec.RecordWebAuthnRegistration(ctx, "ML-DSA-87")

	for _, want := range []string{
		"iam.auth.events",
		"iam.rate_limits",
		"iam.tenant.lifecycle",
		"iam.authn.attempts",
		"iam.access_resolve.outcomes",
		"iam.access_resolve.duration",
		"iam.webauthn.credential.registrations",
	} {
		if !prov.HasMetric(t, want) {
			t.Fatalf("expected OTel metric %q in collected metrics", want)
		}
	}
	if got := prov.CounterInt64(t, "iam.webauthn.credential.registrations", attribute.String("cose_alg", "ML-DSA-87")); got != 1 {
		t.Fatalf("iam.webauthn.credential.registrations{cose_alg=ML-DSA-87} = %d, want 1", got)
	}
}
