// Package oauthprov provides concrete external OAuth2 and OIDC IdentityProvider drivers.
package oauthprov

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/kernel/httpclient"
	"github.com/felinics/memoh/v2/server/kernel/oidckit"
)

const (
	defaultExchangeTimeout     = oidckit.DefaultTimeout
	iamScopeName               = "github.com/felinics/memoh/v2/server/domains/iam"
	metricOAuthProviderLatency = "iam.oauth.provider.duration"
	oauthOpExchange            = oidckit.OpExchange
	oauthOpUserinfo            = "userinfo"
	oauthOutcomeOK             = "ok"
	oauthOutcomeError          = "error"
)

// CommonOptions holds shared HTTP, telemetry, clock, and logging dependencies for provider drivers.
type CommonOptions struct {
	HTTP           httpclient.Config
	MeterProvider  metric.MeterProvider
	TracerProvider trace.TracerProvider
	Logger         *slog.Logger
	Now            func() time.Time
}

type providerBase struct {
	name             string
	httpClient       *http.Client
	providerDuration metric.Float64Histogram
	logger           *slog.Logger
	nowFn            func() time.Time
}

// DefaultAllowedSigningAlgs returns the default PQC/CNSA 2.0-aligned OIDC ID token signing algorithms
// supported by go-oidc/v3.
func DefaultAllowedSigningAlgs() []string {
	return oidckit.DefaultAllowedSigningAlgs()
}

// ValidateAllowedSigningAlgs validates an operator-supplied list of asymmetric OIDC JWS signing algorithms.
func ValidateAllowedSigningAlgs(algs []string) error {
	return oidckit.ValidateAllowedSigningAlgs(algs)
}

// EndpointOrigin normalizes an HTTP/HTTPS URL to scheme://host[:port].
func EndpointOrigin(endpoint string) string {
	return oidckit.EndpointOrigin(endpoint)
}

func resolveAllowedSigningAlgs(configured []string) []string {
	return oidckit.ResolveAllowedSigningAlgs(configured)
}

func newProviderBase(name string, opts CommonOptions) providerBase {
	mp := opts.MeterProvider
	if mp == nil {
		mp = otel.GetMeterProvider()
	}
	durationHist, err := mp.Meter(iamScopeName).Float64Histogram(
		metricOAuthProviderLatency,
		metric.WithUnit("s"),
		metric.WithDescription("Duration of outbound OAuth/OIDC provider requests by provider, operation, and outcome."),
	)
	if err != nil {
		durationHist = nil
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return providerBase{
		name:             strings.ToLower(strings.TrimSpace(name)),
		httpClient:       oidckit.NewHTTPClient(opts.HTTP, opts.TracerProvider, opts.MeterProvider),
		providerDuration: durationHist,
		logger:           opts.Logger,
		nowFn:            nowFn,
	}
}

func (b *providerBase) now() time.Time {
	if b.nowFn != nil {
		return b.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (b *providerBase) exchangeTimeout() time.Duration {
	if b.httpClient != nil && b.httpClient.Timeout > 0 {
		return b.httpClient.Timeout
	}
	return defaultExchangeTimeout
}

func (b *providerBase) recordDuration(ctx context.Context, operation string, err error, dur time.Duration) {
	if err != nil && b.logger != nil {
		b.logger.WarnContext(
			ctx,
			"oauth_upstream_request_failed",
			slog.String("provider", b.providerLabel()),
			slog.String("operation", operation),
			slog.Duration("duration", dur),
			slog.String("error", err.Error()),
		)
	}
	if b == nil || b.providerDuration == nil {
		return
	}
	outcome := oauthOutcomeOK
	if err != nil {
		outcome = oauthOutcomeError
	}
	b.providerDuration.Record(ctx, dur.Seconds(), metric.WithAttributes(
		attribute.String("provider", b.providerLabel()),
		attribute.String("operation", operation),
		attribute.String("outcome", outcome),
	))
}

func (b *providerBase) providerLabel() string {
	if b.name == "" {
		return "unknown"
	}
	return b.name
}

func normalizeAllowedOrigins(configured []string, fallbackEndpoint string) []string {
	return oidckit.NormalizeAllowedOrigins(configured, fallbackEndpoint)
}

func originAllowed(endpoint string, allowedOrigins []string) bool {
	return oidckit.OriginAllowed(endpoint, allowedOrigins)
}
