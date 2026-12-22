// Package storage provides S3-compatible AWS Signature Version 4 and local filesystem
// object storage clients with OpenTelemetry tracing and metrics.
package storage

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/httpclient"
)

const (
	defaultRegion         = "auto"
	defaultPresignTTL     = 15 * time.Minute
	defaultMaxPresignTTL  = time.Hour
	defaultMaxUploadBytes = 100 << 20
	storageScopeName      = "github.com/felinics/memoh/v2/server/kernel/storage"
	metricBlobDuration    = "blob.operation.duration"
	metricBlobOperations  = "blob.operations"
	metricUnitSeconds     = "s"
	metricUnitOperation   = "{operation}"
)

// Config configures S3 / R2 / MinIO endpoints, credentials, presign guardrails, and outbound HTTP transport.
type Config struct {
	// Endpoint is the internal S3-compatible endpoint URL used by backend services.
	Endpoint string `json:"endpoint"`
	// PublicEndpoint overrides Endpoint when minting browser-facing presigned URLs.
	PublicEndpoint string `json:"public_endpoint,omitzero"`
	// Region specifies the SigV4 signing region (for example auto or us-east-1).
	Region string `json:"region"`
	// Bucket is the target object storage bucket name.
	Bucket string `json:"bucket"`
	// AccessKeyID is the S3 access key identifier.
	AccessKeyID string `json:"access_key_id"`
	// SecretAccessKey is the S3 secret key used for SigV4 signing.
	SecretAccessKey config.Secret `json:"secret_access_key"`
	// UsePathStyle forces path-style bucket URLs instead of virtual-hosted-style URLs.
	UsePathStyle bool `json:"use_path_style,omitzero"`
	// DefaultPresignTTL sets the default lifetime for presigned URLs when omitted by callers.
	DefaultPresignTTL time.Duration `json:"default_presign_ttl"`
	// MaxPresignTTL sets the upper bound for presigned URL lifetimes.
	MaxPresignTTL time.Duration `json:"max_presign_ttl"`
	// MaxUploadBytes bounds the maximum allowed object upload size in bytes.
	MaxUploadBytes int64 `json:"max_upload_bytes"`
	// AllowedContentTypes restricts permitted MIME types for uploads (empty allows any).
	AllowedContentTypes []string `json:"allowed_content_types,omitzero"`
	// HTTP configures timeouts and connection pooling for server-side storage requests.
	HTTP httpclient.Config `json:"http"`
}

// Option customizes Client construction for deterministic clock testing or custom OTel/HTTP wiring.
type Option func(*clientOptions)

// Client signs presigned S3/R2/MinIO URLs and executes authenticated server-side object storage operations.
type Client struct {
	cfg                 Config
	region              string
	bucket              string
	accessKeyID         string
	secretAccessKey     string
	internalBase        *url.URL
	publicBase          *url.URL
	allowedContentTypes []string
	httpClient          *http.Client
	now                 func() time.Time
	tracer              trace.Tracer
	durationHist        metric.Float64Histogram
	opCounter           metric.Int64Counter
}

type clientOptions struct {
	httpClient     *http.Client
	now            func() time.Time
	tracerProvider trace.TracerProvider
	meterProvider  metric.MeterProvider
}

// DefaultConfig returns production-safe S3/R2 object storage defaults (15m default TTL, 1h max TTL, 100 MiB max upload).
func DefaultConfig() Config {
	return Config{
		Region:            defaultRegion,
		DefaultPresignTTL: defaultPresignTTL,
		MaxPresignTTL:     defaultMaxPresignTTL,
		MaxUploadBytes:    defaultMaxUploadBytes,
		HTTP:              httpclient.DefaultTrustedConfig(),
	}
}

// WithHTTPClient overrides the default httpclient.NewTrusted client used by HeadObject and DeleteObject.
func WithHTTPClient(hc *http.Client) Option {
	return func(o *clientOptions) {
		if hc != nil {
			o.httpClient = hc
		}
	}
}

// WithClock overrides time.Now for deterministic SigV4 signature generation in tests.
func WithClock(now func() time.Time) Option {
	return func(o *clientOptions) {
		if now != nil {
			o.now = now
		}
	}
}

// WithTracerProvider overrides the TracerProvider used for blob.* spans.
func WithTracerProvider(tp trace.TracerProvider) Option {
	return func(o *clientOptions) {
		if tp != nil {
			o.tracerProvider = tp
		}
	}
}

// WithMeterProvider overrides the MeterProvider used for blob.operation.* metrics.
func WithMeterProvider(mp metric.MeterProvider) Option {
	return func(o *clientOptions) {
		if mp != nil {
			o.meterProvider = mp
		}
	}
}

// NewOptional returns (nil, nil) when cfg is unconfigured and has valid limit/transport defaults;
// otherwise it overlays defaults, validates cfg, and constructs a Client so partially or invalidly configured storage fails fast.
func NewOptional(cfg Config, opts ...Option) (*Client, error) {
	if !cfg.IsConfigured() {
		if err := cfg.validateUnconfigured(); err != nil {
			return nil, err
		}
		return nil, nil //nolint:nilnil // Unconfigured optional object storage is intentionally disabled.
	}
	return New(cfg.Resolve(), opts...)
}

// New validates cfg and constructs an OTel-instrumented object storage Client.
func New(cfg Config, opts ...Option) (*Client, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	internalBase, publicBase, err := resolveEndpoints(cfg)
	if err != nil {
		return nil, err
	}

	cOpts := resolveClientOptions(cfg, opts)
	allowed := normalizeAllowedContentTypes(cfg.AllowedContentTypes)
	durHist, opCnt, err := newBlobMetrics(cOpts.meterProvider)
	if err != nil {
		return nil, err
	}

	return &Client{
		cfg:                 cfg,
		region:              strings.TrimSpace(cfg.Region),
		bucket:              strings.TrimSpace(cfg.Bucket),
		accessKeyID:         strings.TrimSpace(cfg.AccessKeyID),
		secretAccessKey:     cfg.SecretAccessKey.ExposeSecret(),
		internalBase:        internalBase,
		publicBase:          publicBase,
		allowedContentTypes: allowed,
		httpClient:          cOpts.httpClient,
		now:                 cOpts.now,
		tracer:              cOpts.tracerProvider.Tracer(storageScopeName),
		durationHist:        durHist,
		opCounter:           opCnt,
	}, nil
}

// Resolve returns a copy of c with DefaultConfig values merged over unset fields
// so callers can normalize partial programmatic configs without reflection zero-checks.
func (c Config) Resolve() Config {
	def := DefaultConfig()
	if strings.TrimSpace(c.Region) == "" && !hasControlChars(c.Region) {
		c.Region = def.Region
	}
	if c.DefaultPresignTTL == 0 {
		c.DefaultPresignTTL = def.DefaultPresignTTL
	}
	if c.MaxPresignTTL == 0 {
		c.MaxPresignTTL = def.MaxPresignTTL
	}
	if c.MaxUploadBytes == 0 {
		c.MaxUploadBytes = def.MaxUploadBytes
	}
	c.AllowedContentTypes = slices.Clone(c.AllowedContentTypes)
	c.HTTP = resolveHTTPConfig(c.HTTP, def.HTTP)
	return c
}

// Validate enforces endpoint syntax, credential presence, presign TTL bounds, upload size caps, and HTTP transport rules.
func (c Config) Validate() error {
	var errs []error
	c.appendEndpointErrors(&errs)
	c.appendScopeAndCredentialErrors(&errs)
	c.appendLimitErrors(&errs)
	return errors.Join(errs...)
}

// ValidateEnv enforces environment-aware security invariants in addition to Validate when storage is configured.
// Outside development (!isDev), plaintext http:// endpoints, loopback/localhost endpoints, and dev/placeholder
// credentials are rejected.
func (c Config) ValidateEnv(isDev bool) error {
	return c.ValidateEnvWithTransport(isDev, false)
}

// ValidateEnvWithTransport enforces environment-aware security invariants when storage is configured,
// and still validates limit and HTTP transport bounds when storage is unconfigured so invalid values fail fast.
// Weak or dev/placeholder credentials are always rejected outside development (!isDev), while
// allowPrivateNetwork permits plain-HTTP and private/container endpoints in private_network transport mode.
func (c Config) ValidateEnvWithTransport(isDev, allowPrivateNetwork bool) error {
	if !c.IsConfigured() {
		return c.validateUnconfigured()
	}
	var errs []error
	if err := c.Validate(); err != nil {
		errs = append(errs, err)
	}
	if isDev {
		return errors.Join(errs...)
	}
	if !allowPrivateNetwork {
		c.appendNonDevEndpointErrors(&errs)
	}
	c.appendNonDevCredentialErrors(&errs)
	return errors.Join(errs...)
}

// IsConfigured reports whether any endpoint, bucket, credential, or explicit non-default storage field is set on c.
func (c Config) IsConfigured() bool {
	region := strings.TrimSpace(c.Region)
	return strings.TrimSpace(c.Endpoint) != "" ||
		strings.TrimSpace(c.PublicEndpoint) != "" ||
		strings.TrimSpace(c.Bucket) != "" ||
		strings.TrimSpace(c.AccessKeyID) != "" ||
		strings.TrimSpace(c.SecretAccessKey.ExposeSecret()) != "" ||
		c.UsePathStyle ||
		len(c.AllowedContentTypes) > 0 ||
		c.HTTP.AllowTLS12 ||
		c.HTTP.DisableRedirects ||
		hasControlChars(c.Region) ||
		(region != "" && region != defaultRegion)
}

// AllowsContentType reports whether c.AllowedContentTypes permits contentType (empty allowlist permits any valid media type).
func (c Config) AllowsContentType(contentType string) bool {
	norm := normalizeMediaType(contentType)
	if norm == "" {
		return false
	}
	return contentTypeMatchesAllowlist(normalizeAllowedContentTypes(c.AllowedContentTypes), norm)
}

func (c Config) validateUnconfigured() error {
	resolved := c.Resolve()
	var errs []error
	resolved.appendLimitErrors(&errs)
	return errors.Join(errs...)
}

func (c Config) appendNonDevEndpointErrors(errs *[]error) {
	appendNonDevEndpointURL(errs, "endpoint", c.Endpoint)
	if strings.TrimSpace(c.PublicEndpoint) != "" {
		appendNonDevEndpointURL(errs, "public_endpoint", c.PublicEndpoint)
	}
}

func appendNonDevEndpointURL(errs *[]error, field, raw string) {
	u, err := parseBaseEndpoint(field, raw)
	if err != nil {
		return
	}
	if u.Scheme != schemeHTTPS {
		*errs = append(*errs, fmt.Errorf("storage: %s must use https:// outside dev", field))
	}
	if httpclient.IsLoopbackOrUnspecifiedHost(u.Hostname()) {
		*errs = append(*errs, fmt.Errorf("storage: %s must not target loopback/localhost outside dev", field))
	}
}

func (c Config) appendNonDevCredentialErrors(errs *[]error) {
	if strings.TrimSpace(c.AccessKeyID) != "" && config.IsWeakDevSecret(c.AccessKeyID) {
		*errs = append(*errs, errors.New("storage: access_key_id must not use a dev or placeholder credential outside dev"))
	}
	if strings.TrimSpace(c.SecretAccessKey.ExposeSecret()) != "" && config.IsWeakDevSecret(c.SecretAccessKey.ExposeSecret()) {
		*errs = append(*errs, errors.New("storage: secret_access_key must not use a dev or placeholder credential outside dev"))
	}
}

func (c Config) appendEndpointErrors(errs *[]error) {
	if _, err := parseBaseEndpoint("endpoint", c.Endpoint); err != nil {
		*errs = append(*errs, err)
	}
	if strings.TrimSpace(c.PublicEndpoint) != "" {
		if _, err := parseBaseEndpoint("public_endpoint", c.PublicEndpoint); err != nil {
			*errs = append(*errs, err)
		}
	}
}

func (c Config) appendScopeAndCredentialErrors(errs *[]error) {
	region := strings.TrimSpace(c.Region)
	switch {
	case hasControlChars(c.Region):
		*errs = append(*errs, fmt.Errorf("storage: invalid region %q", c.Region))
	case region == "":
		*errs = append(*errs, errors.New("storage: region is required"))
	case !isSafeScopeToken(region):
		*errs = append(*errs, fmt.Errorf("storage: invalid region %q", c.Region))
	}

	bucket := strings.TrimSpace(c.Bucket)
	if bucket == "" {
		*errs = append(*errs, errors.New("storage: bucket is required"))
	} else if !isValidBucketName(bucket) {
		*errs = append(*errs, fmt.Errorf("storage: invalid bucket %q", c.Bucket))
	}

	accessKey := strings.TrimSpace(c.AccessKeyID)
	if accessKey == "" {
		*errs = append(*errs, errors.New("storage: access_key_id is required"))
	} else if strings.ContainsAny(accessKey, " /\t\r\n") {
		*errs = append(*errs, errors.New("storage: access_key_id must not contain whitespace or '/'"))
	}

	if strings.TrimSpace(c.SecretAccessKey.ExposeSecret()) == "" {
		*errs = append(*errs, errors.New("storage: secret_access_key is required"))
	}
}

func (c Config) appendLimitErrors(errs *[]error) {
	if c.DefaultPresignTTL < time.Second || c.DefaultPresignTTL > maxSigV4TTL {
		*errs = append(*errs, errors.New("storage: default_presign_ttl must be between 1s and 168h"))
	}
	if c.MaxPresignTTL < time.Second || c.MaxPresignTTL > maxSigV4TTL {
		*errs = append(*errs, errors.New("storage: max_presign_ttl must be between 1s and 168h"))
	} else if c.DefaultPresignTTL > c.MaxPresignTTL {
		*errs = append(*errs, errors.New("storage: default_presign_ttl must not exceed max_presign_ttl"))
	}

	appendStoreLimitErrors(errs, c.MaxUploadBytes, c.AllowedContentTypes)
	*errs = append(*errs, c.HTTP.Validate())
}

func resolveHTTPConfig(cfg, def httpclient.Config) httpclient.Config {
	if cfg == (httpclient.Config{}) {
		return def
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = def.Timeout
	}
	if cfg.DialTimeout == 0 {
		cfg.DialTimeout = def.DialTimeout
	}
	if cfg.KeepAlive == 0 {
		cfg.KeepAlive = def.KeepAlive
	}
	if cfg.TLSHandshakeTimeout == 0 {
		cfg.TLSHandshakeTimeout = def.TLSHandshakeTimeout
	}
	if cfg.ResponseHeaderTimeout == 0 {
		cfg.ResponseHeaderTimeout = def.ResponseHeaderTimeout
	}
	if cfg.IdleConnTimeout == 0 {
		cfg.IdleConnTimeout = def.IdleConnTimeout
	}
	if cfg.MaxIdleConns == 0 {
		cfg.MaxIdleConns = def.MaxIdleConns
	}
	if cfg.MaxIdleConnsPerHost == 0 {
		if cfg.MaxIdleConns > 0 {
			cfg.MaxIdleConnsPerHost = min(def.MaxIdleConnsPerHost, cfg.MaxIdleConns)
		} else {
			cfg.MaxIdleConnsPerHost = def.MaxIdleConnsPerHost
		}
	}
	return cfg
}

func resolveEndpoints(cfg Config) (*url.URL, *url.URL, error) {
	internalBase, err := parseBaseEndpoint("endpoint", cfg.Endpoint)
	if err != nil {
		return nil, nil, err
	}
	publicBase := internalBase
	if strings.TrimSpace(cfg.PublicEndpoint) != "" {
		publicBase, err = parseBaseEndpoint("public_endpoint", cfg.PublicEndpoint)
		if err != nil {
			return nil, nil, err
		}
	}
	return internalBase, publicBase, nil
}

func applyClientOptions(opts []Option) clientOptions {
	cOpts := clientOptions{now: time.Now}
	for _, fn := range opts {
		if fn != nil {
			fn(&cOpts)
		}
	}
	if cOpts.tracerProvider == nil {
		cOpts.tracerProvider = otel.GetTracerProvider()
	}
	if cOpts.meterProvider == nil {
		cOpts.meterProvider = otel.GetMeterProvider()
	}
	return cOpts
}

func resolveClientOptions(cfg Config, opts []Option) clientOptions {
	cOpts := applyClientOptions(opts)
	if cOpts.httpClient == nil {
		// Suppress otelhttp's raw url.full child span so object keys/tokens never leak in exported traces;
		// Client emits canonical "blob.head" / "blob.delete" SpanKindClient spans directly.
		cOpts.httpClient = httpclient.NewTrusted(
			cfg.HTTP,
			otelhttp.WithTracerProvider(noop.NewTracerProvider()),
		)
	}
	return cOpts
}

func normalizeAllowedContentTypes(raw []string) []string {
	allowed := make([]string, 0, len(raw))
	for _, ct := range raw {
		allowed = append(allowed, normalizeMediaType(ct))
	}
	return allowed
}

func newBlobMetrics(mp metric.MeterProvider) (metric.Float64Histogram, metric.Int64Counter, error) {
	meter := mp.Meter(storageScopeName)
	durHist, err := meter.Float64Histogram(
		metricBlobDuration,
		metric.WithUnit(metricUnitSeconds),
		metric.WithDescription("Duration of object storage operations in seconds."),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("storage: create duration histogram: %w", err)
	}
	opCnt, err := meter.Int64Counter(
		metricBlobOperations,
		metric.WithUnit(metricUnitOperation),
		metric.WithDescription("Count of object storage operations."),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("storage: create operations counter: %w", err)
	}
	return durHist, opCnt, nil
}
