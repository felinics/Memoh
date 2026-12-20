// Package metrics owns OpenTelemetry counters and histograms for IAM.
package metrics

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// Exported metric labels and outcome vocabulary shared by IAM services.
const (
	LabelUnknown          = "unknown"
	OutcomeSuccess        = "success"
	OutcomeFailure        = "failure"
	OutcomeDenied         = "denied"
	OutcomeError          = "error"
	OutcomeOther          = "other"
	OutcomeMFARequired    = "mfa_required"
	OutcomeSignupRequired = "signup_required"
	OutcomeLinkRequired   = "link_required"
	OutcomeRateLimited    = "rate_limited"
	OutcomePending        = "pending"
	OutcomeSlowDown       = "slow_down"
	OutcomeExpired        = "expired"
	OutcomeOK             = "ok"

	AuthnMethodEmailOTP       = "email_otp"
	AuthnMethodPassword       = "password"
	AuthnMethodPasskey        = "passkey"
	AuthnMethodTOTPMFA        = "totp_mfa"
	AuthnMethodRecoveryCode   = "recovery_code"
	AuthnMethodDeviceFlow     = "device_flow"
	AuthnMethodStepUp         = "step_up"
	AuthnMethodSignupComplete = "signup_complete"
	AuthnMethodOAuthPrefix    = "oauth_"

	AccessOutcomeAllowed         = "allowed"
	AccessOutcomeInvalidToken    = "invalid_token"
	AccessOutcomeUnrecognized    = "unrecognized"
	AccessOutcomeTenantMismatch  = "tenant_mismatch"
	AccessOutcomePermDenied      = "permission_denied"
	AccessOutcomeTenantSuspended = "tenant_suspended"
	AccessOutcomeError           = "error"

	AccessCacheNegativeHit = "negative_hit"
	AccessCacheDBLookup    = "db_lookup"
	AccessCacheSkipped     = "skipped"

	iamMeterName                = "github.com/felinics/memoh/v2/server/domains/iam"
	metricAuthEvents            = "iam.auth.events"
	metricRateLimits            = "iam.rate_limits"
	metricTenantLifecycle       = "iam.tenant.lifecycle"
	metricAuthnAttempts         = "iam.authn.attempts"
	metricAccessResolveOutcomes = "iam.access_resolve.outcomes"
	metricAccessResolveDuration = "iam.access_resolve.duration"
	//nolint:gosec // G101: OpenTelemetry metric name, not a credential.
	metricWebAuthnCredRegistrations = "iam.webauthn.credential.registrations"
	metricAttrAction                = "action"
	metricAttrOutcome               = "outcome"
	metricAttrBucket                = "bucket"
	metricAttrMethod                = "method"
	//nolint:gosec // G101: OpenTelemetry attribute key, not a credential.
	metricAttrCredentialKind = "credential_kind"
	metricAttrCache          = "cache"
	metricAttrCOSEAlg        = "cose_alg"
	maxMetricLabelLen        = 64
)

// Recorder wraps all synchronous IAM OpenTelemetry counters and histograms.
type Recorder struct {
	authEvents                metric.Int64Counter
	rateLimits                metric.Int64Counter
	tenantLifecycle           metric.Int64Counter
	authnAttempts             metric.Int64Counter
	accessResolveOutcomes     metric.Int64Counter
	accessResolveDuration     metric.Float64Histogram
	webauthnCredRegistrations metric.Int64Counter
}

// New constructs an IAM OpenTelemetry metrics Recorder.
func New(mp metric.MeterProvider, logger *slog.Logger) *Recorder {
	if mp == nil {
		mp = otel.GetMeterProvider()
	}
	meter := mp.Meter(iamMeterName)
	r := &Recorder{}
	r.initInstruments(meter, logger)
	return r
}

// RecordAuthEvent increments iam.auth.events.
func (r *Recorder) RecordAuthEvent(ctx context.Context, action, outcome string) {
	if r == nil || r.authEvents == nil {
		return
	}
	r.authEvents.Add(ctx, 1, metric.WithAttributes(
		attribute.String(metricAttrAction, normalizeBoundedLabel(action)),
		attribute.String(metricAttrOutcome, normalizeOutcomeLabel(outcome)),
	))
}

// RecordRateLimit increments iam.rate_limits.
func (r *Recorder) RecordRateLimit(ctx context.Context, bucket, outcome string) {
	if r == nil || r.rateLimits == nil {
		return
	}
	r.rateLimits.Add(ctx, 1, metric.WithAttributes(
		attribute.String(metricAttrBucket, normalizeBoundedLabel(bucket)),
		attribute.String(metricAttrOutcome, normalizeBoundedLabel(outcome)),
	))
}

// RecordTenantLifecycle increments iam.tenant.lifecycle.
func (r *Recorder) RecordTenantLifecycle(ctx context.Context, action, outcome string) {
	if r == nil || r.tenantLifecycle == nil {
		return
	}
	r.tenantLifecycle.Add(ctx, 1, metric.WithAttributes(
		attribute.String(metricAttrAction, normalizeBoundedLabel(action)),
		attribute.String(metricAttrOutcome, normalizeBoundedLabel(outcome)),
	))
}

// RecordAuthnAttempt increments iam.authn.attempts.
func (r *Recorder) RecordAuthnAttempt(ctx context.Context, method, outcome string) {
	if r == nil || r.authnAttempts == nil {
		return
	}
	r.authnAttempts.Add(ctx, 1, metric.WithAttributes(
		attribute.String(metricAttrMethod, normalizeBoundedLabel(method)),
		attribute.String(metricAttrOutcome, normalizeBoundedLabel(outcome)),
	))
}

// RecordAuthnResult classifies an auth outcome/error and increments iam.authn.attempts.
func (r *Recorder) RecordAuthnResult(ctx context.Context, method string, authOutcome public.AuthOutcome, err error) {
	if r == nil {
		return
	}
	var outcome string
	switch {
	case err != nil:
		if hasErrCode(err, public.CodeRateLimited) {
			outcome = OutcomeRateLimited
		} else {
			outcome = OutcomeFailure
		}
	case authOutcome == public.AuthOutcomeMFARequired:
		outcome = OutcomeMFARequired
	case authOutcome == public.AuthOutcomeSignupRequired:
		outcome = OutcomeSignupRequired
	case authOutcome == public.AuthOutcomeWaitlistRequired, authOutcome == public.AuthOutcomeInviteRequired:
		outcome = OutcomeDenied
	default:
		outcome = OutcomeSuccess
	}
	r.RecordAuthnAttempt(ctx, method, outcome)
}

// RecordDevicePollAttempt classifies a device flow poll outcome and increments iam.authn.attempts.
func (r *Recorder) RecordDevicePollAttempt(ctx context.Context, action domain.PollAction, err error) {
	if r == nil {
		return
	}
	var outcome string
	switch {
	case action == domain.PollActionPending:
		outcome = OutcomePending
	case action == domain.PollActionSlowDown:
		outcome = OutcomeSlowDown
	case hasErrCode(err, public.CodeDeviceAccessDenied):
		outcome = OutcomeDenied
	case hasErrCode(err, public.CodeDeviceExpiredToken):
		outcome = OutcomeExpired
	default:
		outcome = OutcomeFailure
	}
	r.RecordAuthnAttempt(ctx, AuthnMethodDeviceFlow, outcome)
}

// RecordAccessResolve records outcome counts and duration for internal ResolveAccess calls.
func (r *Recorder) RecordAccessResolve(ctx context.Context, kind, outcome, cache string, dur time.Duration) {
	if r == nil {
		return
	}
	k := normalizeBoundedLabel(kind)
	o := normalizeBoundedLabel(outcome)
	if r.accessResolveOutcomes != nil {
		r.accessResolveOutcomes.Add(ctx, 1, metric.WithAttributes(
			attribute.String(metricAttrCredentialKind, k),
			attribute.String(metricAttrOutcome, o),
			attribute.String(metricAttrCache, normalizeBoundedLabel(cache)),
		))
	}
	if r.accessResolveDuration != nil {
		histOutcome := OutcomeError
		if outcome == AccessOutcomeAllowed || outcome == AccessOutcomeInvalidToken ||
			outcome == AccessOutcomeUnrecognized || outcome == AccessOutcomeTenantMismatch ||
			outcome == AccessOutcomePermDenied || outcome == AccessOutcomeTenantSuspended {
			histOutcome = OutcomeOK
		}
		r.accessResolveDuration.Record(ctx, dur.Seconds(), metric.WithAttributes(
			attribute.String(metricAttrCredentialKind, k),
			attribute.String(metricAttrOutcome, histOutcome),
		))
	}
}

// RecordWebAuthnRegistration increments iam.webauthn.credential.registrations by COSE algorithm label.
func (r *Recorder) RecordWebAuthnRegistration(ctx context.Context, coseAlg string) {
	if r == nil || r.webauthnCredRegistrations == nil {
		return
	}
	r.webauthnCredRegistrations.Add(ctx, 1, metric.WithAttributes(
		attribute.String(metricAttrCOSEAlg, normalizeBoundedLabel(coseAlg)),
	))
}

func (r *Recorder) initInstruments(meter metric.Meter, logger *slog.Logger) {
	var err error
	r.authEvents, err = meter.Int64Counter(
		metricAuthEvents,
		metric.WithUnit("{event}"),
		metric.WithDescription("Count of IAM authentication and security events by action and outcome."),
	)
	logMetricErr(logger, metricAuthEvents, err)

	r.rateLimits, err = meter.Int64Counter(
		metricRateLimits,
		metric.WithUnit("{decision}"),
		metric.WithDescription("Count of IAM rate-limiter rejections and backend outages by bucket prefix."),
	)
	logMetricErr(logger, metricRateLimits, err)

	r.tenantLifecycle, err = meter.Int64Counter(
		metricTenantLifecycle,
		metric.WithUnit("{event}"),
		metric.WithDescription("Count of IAM tenant and account lifecycle transitions by action and outcome."),
	)
	logMetricErr(logger, metricTenantLifecycle, err)

	r.authnAttempts, err = meter.Int64Counter(
		metricAuthnAttempts,
		metric.WithUnit("{attempt}"),
		metric.WithDescription("Count of IAM authentication attempts by method and outcome."),
	)
	logMetricErr(logger, metricAuthnAttempts, err)

	r.accessResolveOutcomes, err = meter.Int64Counter(
		metricAccessResolveOutcomes,
		metric.WithUnit("{request}"),
		metric.WithDescription("Count of internal ResolveAccess decisions by credential kind, outcome, and cache path."),
	)
	logMetricErr(logger, metricAccessResolveOutcomes, err)

	r.accessResolveDuration, err = meter.Float64Histogram(
		metricAccessResolveDuration,
		metric.WithUnit("s"),
		metric.WithDescription("Duration of internal ResolveAccess evaluations by credential kind and outcome."),
	)
	logMetricErr(logger, metricAccessResolveDuration, err)

	r.webauthnCredRegistrations, err = meter.Int64Counter(
		metricWebAuthnCredRegistrations,
		metric.WithUnit("{credential}"),
		metric.WithDescription("Count of registered WebAuthn passkey credentials by COSE algorithm."),
	)
	logMetricErr(logger, metricWebAuthnCredRegistrations, err)
}

func logMetricErr(logger *slog.Logger, instrument string, err error) {
	if err != nil && logger != nil {
		logger.Warn("iam_metric_init_failed", slog.String("instrument", instrument), slog.String("error", err.Error()))
	}
}

func normalizeBoundedLabel(val string) string {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" || len(trimmed) > maxMetricLabelLen {
		return LabelUnknown
	}
	return trimmed
}

func normalizeOutcomeLabel(outcome string) string {
	switch strings.ToLower(strings.TrimSpace(outcome)) {
	case OutcomeSuccess:
		return OutcomeSuccess
	case OutcomeFailure:
		return OutcomeFailure
	case OutcomeDenied:
		return OutcomeDenied
	default:
		return OutcomeOther
	}
}

func hasErrCode(err error, code string) bool {
	typed, ok := errors.AsType[*apperr.Error](err)
	return ok && typed.Code == code
}
