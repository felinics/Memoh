// Package oauthprov provides concrete external OAuth2 and OIDC IdentityProvider drivers.
package oauthprov

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/kernel/httpclient"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

const (
	defaultExchangeTimeout     = 15 * time.Second
	iamScopeName               = "github.com/felinics/memoh/v2/server/domains/iam"
	metricOAuthProviderLatency = "iam.oauth.provider.duration"
	oauthOpDiscover            = "discover"
	oauthOpExchange            = "exchange"
	oauthOpVerifyIDToken       = "verify_id_token"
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
// supported by go-oidc/v3. ES256 and EdDSA are excluded by default; RS256 is included for interoperability
// with external identity providers such as Google and Apple.
func DefaultAllowedSigningAlgs() []string {
	return []string{
		oidc.RS384,
		oidc.RS512,
		oidc.PS384,
		oidc.PS512,
		oidc.ES384,
		oidc.ES512,
		oidc.RS256,
	}
}

// ValidateAllowedSigningAlgs validates an operator-supplied list of asymmetric OIDC JWS signing algorithms.
func ValidateAllowedSigningAlgs(algs []string) error {
	for _, raw := range algs {
		switch strings.TrimSpace(raw) {
		case oidc.RS256, oidc.RS384, oidc.RS512,
			oidc.PS256, oidc.PS384, oidc.PS512,
			oidc.ES256, oidc.ES384, oidc.ES512,
			oidc.EdDSA:
		default:
			return fmt.Errorf("unsupported OIDC signing algorithm %q", raw)
		}
	}
	return nil
}

func resolveAllowedSigningAlgs(configured []string) []string {
	var out []string
	for _, raw := range configured {
		if alg := strings.TrimSpace(raw); alg != "" && !slices.Contains(out, alg) {
			out = append(out, alg)
		}
	}
	if len(out) == 0 {
		return DefaultAllowedSigningAlgs()
	}
	return out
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
		httpClient:       newProviderHTTP(opts.HTTP, opts.TracerProvider, opts.MeterProvider),
		providerDuration: durationHist,
		logger:           opts.Logger,
		nowFn:            nowFn,
	}
}

func newProviderHTTP(cfg httpclient.Config, tp trace.TracerProvider, mp metric.MeterProvider) *http.Client {
	if cfg == (httpclient.Config{}) {
		cfg = httpclient.DefaultTrustedConfig()
	}
	var otelOpts []otelhttp.Option
	if tp != nil {
		otelOpts = append(otelOpts, otelhttp.WithTracerProvider(tp))
	}
	if mp != nil {
		otelOpts = append(otelOpts, otelhttp.WithMeterProvider(mp))
	}
	client := httpclient.NewExternal(cfg, otelOpts...)
	// Never forward authorization codes, client secrets, or access tokens across upstream redirects.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client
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

// EndpointOrigin normalizes an HTTP/HTTPS URL to scheme://host[:port].
func EndpointOrigin(endpoint string) string {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != httpkit.SchemeHTTP && u.Scheme != httpkit.SchemeHTTPS) {
		return ""
	}
	return strings.ToLower(u.Scheme + "://" + u.Host)
}

func normalizeAllowedOrigins(configured []string, fallbackEndpoint string) []string {
	var out []string
	for _, raw := range configured {
		if origin := EndpointOrigin(raw); origin != "" && !slices.Contains(out, origin) {
			out = append(out, origin)
		}
	}
	if len(out) == 0 {
		if origin := EndpointOrigin(fallbackEndpoint); origin != "" {
			out = append(out, origin)
		}
	}
	slices.Sort(out)
	return out
}

func originAllowed(endpoint string, allowedOrigins []string) bool {
	origin := EndpointOrigin(endpoint)
	return origin != "" && slices.Contains(allowedOrigins, origin)
}
