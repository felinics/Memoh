package storage

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/httpclient"
)

// Supported driver discriminators for StoreConfig.
const (
	// DriverNone disables optional object storage.
	DriverNone = "none"
	// DriverLocal stores objects on the local filesystem confined under LocalConfig.Dir via os.Root.
	DriverLocal = "local"
	// DriverS3 stores objects in an S3-compatible bucket using AWS Signature Version 4.
	DriverS3 = "s3"

	maxPublicBaseURLPort = 65535
)

// LocalConfig configures the local filesystem object storage driver.
type LocalConfig struct {
	// Dir is the root directory path where objects are stored when Driver is "local".
	Dir string `json:"dir,omitzero" doc:"Root directory path for local filesystem object storage (required when driver=local)"`
}

// S3StoreConfig configures S3-compatible bucket settings for server-side Store operations without presign options.
type S3StoreConfig struct {
	// Endpoint is the internal S3-compatible endpoint URL used by backend services.
	Endpoint string `json:"endpoint,omitzero" doc:"S3-compatible endpoint URL (required when driver=s3)"`
	// Region specifies the SigV4 signing region (for example auto or us-east-1).
	Region string `json:"region,omitzero" doc:"SigV4 signing region (defaults to auto)"`
	// Bucket is the target object storage bucket name.
	Bucket string `json:"bucket,omitzero" doc:"Target S3-compatible bucket name (required when driver=s3)"`
	// AccessKeyID is the S3 access key identifier.
	AccessKeyID string `json:"access_key_id,omitzero" doc:"S3 access key identifier (required when driver=s3)"`
	// SecretAccessKey is the S3 secret key used for SigV4 signing.
	SecretAccessKey config.Secret `json:"secret_access_key,omitzero" doc:"S3 secret access key used for SigV4 signing (required when driver=s3)"`
	// UsePathStyle forces path-style bucket URLs instead of virtual-hosted-style URLs.
	UsePathStyle bool `json:"use_path_style,omitzero" doc:"Use path-style bucket URLs instead of virtual-hosted-style URLs"`
	// HTTP configures timeouts and connection pooling for server-side S3 requests.
	HTTP httpclient.Config `json:"http,omitzero" doc:"Outbound HTTP client timeout and connection pool settings for S3 requests"`
}

// StoreConfig is a discriminated configuration selecting disabled ("none"), local filesystem ("local"),
// or S3-compatible ("s3") object storage alongside optional CDN public_base_url delivery settings.
type StoreConfig struct {
	// Driver selects the active object storage backend ("none", "local", or "s3"; empty defaults to "none").
	Driver string `json:"driver,omitzero" schema:"enum=none|local|s3" doc:"Object storage backend driver: none (disabled), local (filesystem), or s3 (S3-compatible bucket)"`
	// PublicBaseURL optionally sets an external public/CDN base URL serving stored keys at <public_base_url>/<key>.
	PublicBaseURL string `json:"public_base_url,omitzero" doc:"Optional public or CDN base URL serving objects directly at <public_base_url>/<key>"`
	// MaxUploadBytes bounds the maximum allowed object upload size in bytes.
	MaxUploadBytes int64 `json:"max_upload_bytes,omitzero" doc:"Maximum allowed object upload size in bytes"`
	// AllowedContentTypes restricts permitted MIME types for uploads (empty allows any valid MIME type).
	AllowedContentTypes []string `json:"allowed_content_types,omitzero" doc:"Allowed MIME types for uploads (empty permits any valid MIME type)"`
	// Local holds local filesystem driver settings (valid only when Driver is "local").
	Local LocalConfig `json:"local,omitzero" doc:"Local filesystem driver settings (valid only when driver=local)"`
	// S3 holds S3-compatible driver settings (valid only when Driver is "s3").
	S3 S3StoreConfig `json:"s3,omitzero" doc:"S3-compatible driver settings (valid only when driver=s3)"`
}

// DefaultStoreConfig returns disabled object storage defaults (driver "none", 100 MiB max upload, default S3 HTTP bounds).
func DefaultStoreConfig() StoreConfig {
	return StoreConfig{
		Driver:         DriverNone,
		MaxUploadBytes: defaultMaxUploadBytes,
		S3: S3StoreConfig{
			Region: defaultRegion,
			HTTP:   httpclient.DefaultTrustedConfig(),
		},
	}
}

func noopStoreClose() error {
	return nil
}

// NewOptionalStore returns (nil, nil, nil) when cfg selects the disabled ("none") driver with no driver-specific fields
// and valid guardrails; otherwise it resolves defaults, validates cfg, and constructs an active Store alongside its
// cleanup closer function.
func NewOptionalStore(cfg StoreConfig, opts ...Option) (Store, func() error, error) {
	if !cfg.IsConfigured() {
		if err := cfg.Validate(); err != nil {
			return nil, nil, err
		}
		return nil, nil, nil
	}
	return NewStore(cfg, opts...)
}

// NewStore resolves defaults, validates cfg, and constructs an active Store backed by either *LocalStore or *Client
// alongside a non-nil cleanup closer function that releases backend-owned resources (such as os.Root handles).
func NewStore(cfg StoreConfig, opts ...Option) (Store, func() error, error) {
	resolved := cfg.Resolve()
	if err := resolved.Validate(); err != nil {
		return nil, nil, err
	}
	switch resolved.EffectiveDriver() {
	case DriverLocal:
		ls, err := newLocalStore(resolved, opts...)
		if err != nil {
			return nil, nil, err
		}
		return ls, ls.Close, nil
	case DriverS3:
		client, err := New(resolved.toS3Config(), opts...)
		if err != nil {
			return nil, nil, err
		}
		return client, noopStoreClose, nil
	default:
		return nil, nil, errors.New(`storage: driver must be "local" or "s3"`)
	}
}

// Resolve returns a copy of c with DefaultStoreConfig values merged over unset fields
// without masking contradictory driver settings.
func (c StoreConfig) Resolve() StoreConfig {
	def := DefaultStoreConfig()
	if !hasControlChars(c.Driver) {
		c.Driver = c.EffectiveDriver()
	}
	if c.MaxUploadBytes == 0 {
		c.MaxUploadBytes = def.MaxUploadBytes
	}
	c.AllowedContentTypes = slices.Clone(c.AllowedContentTypes)

	switch c.EffectiveDriver() {
	case DriverS3:
		if strings.TrimSpace(c.S3.Region) == "" && !hasControlChars(c.S3.Region) {
			c.S3.Region = def.S3.Region
		}
		c.S3.HTTP = resolveHTTPConfig(c.S3.HTTP, def.S3.HTTP)
	case DriverNone:
		if strings.TrimSpace(c.S3.Region) == "" && !hasControlChars(c.S3.Region) {
			c.S3.Region = def.S3.Region
		}
		if c.S3.HTTP == (httpclient.Config{}) {
			c.S3.HTTP = def.S3.HTTP
		}
	}
	return c
}

// EffectiveDriver returns the normalized driver name, mapping an empty driver string to DriverNone.
func (c StoreConfig) EffectiveDriver() string {
	if hasControlChars(c.Driver) {
		return c.Driver
	}
	trimmed := strings.ToLower(strings.TrimSpace(c.Driver))
	if trimmed == "" {
		return DriverNone
	}
	return trimmed
}

// IsConfigured reports whether c selects an active or invalid driver, or carries any driver-specific or public base URL fields.
func (c StoreConfig) IsConfigured() bool {
	return c.EffectiveDriver() != DriverNone || c.hasDriverSettings()
}

// AllowsContentType reports whether c.AllowedContentTypes permits contentType (empty allowlist permits any valid media type).
func (c StoreConfig) AllowsContentType(contentType string) bool {
	norm := normalizeMediaType(contentType)
	if norm == "" {
		return false
	}
	return contentTypeMatchesAllowlist(normalizeAllowedContentTypes(c.AllowedContentTypes), norm)
}

// NormalizedPublicBaseURL returns c.PublicBaseURL with a lowercase scheme and no trailing slash,
// or an empty string when unset or syntactically invalid.
func (c StoreConfig) NormalizedPublicBaseURL() string {
	if strings.TrimSpace(c.PublicBaseURL) == "" {
		return ""
	}
	u, err := parsePublicBaseURL(c.PublicBaseURL)
	if err != nil {
		return ""
	}
	return u.String()
}

// S3TargetsOverlap reports whether an S3StoreConfig and a Config target the same
// canonical bucket and endpoint (including the Config's PublicEndpoint).
func S3TargetsOverlap(a S3StoreConfig, b Config) bool {
	bucketA := strings.ToLower(strings.TrimSpace(a.Bucket))
	bucketB := strings.ToLower(strings.TrimSpace(b.Bucket))
	if bucketA == "" || bucketA != bucketB {
		return false
	}
	endpointA := normalizeStorageEndpoint(a.Endpoint)
	if endpointA == "" {
		return false
	}
	return slices.Contains(canonicalStorageEndpoints(b), endpointA)
}

func canonicalStorageEndpoints(cfg Config) []string {
	var out []string
	for _, raw := range []string{cfg.Endpoint, cfg.PublicEndpoint} {
		if norm := normalizeStorageEndpoint(raw); norm != "" {
			out = append(out, norm)
		}
	}
	return out
}

func normalizeStorageEndpoint(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return strings.TrimRight(strings.ToLower(trimmed), "/")
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (scheme == schemeHTTPS && port == "443") || (scheme == schemeHTTP && port == "80") {
		port = ""
	}
	hostPort := host
	if port != "" {
		hostPort = net.JoinHostPort(host, port)
	}
	return scheme + "://" + hostPort + strings.TrimRight(u.EscapedPath(), "/")
}

// Validate enforces discriminated driver rules, cross-driver exclusivity, upload bounds,
// and structural validation of local, S3, and public_base_url settings.
func (c StoreConfig) Validate() error {
	return c.validate(true, true)
}

// ValidateEnv enforces Validate plus non-dev TLS, loopback, and credential hygiene rules.
func (c StoreConfig) ValidateEnv(isDev bool) error {
	return c.ValidateEnvWithTransport(isDev, false)
}

// ValidateEnvWithTransport enforces Validate plus environment-aware transport and credential rules.
// Outside development (!isDev), weak S3 credentials are always rejected, while allowPrivateHTTP
// permits plain HTTP and private/loopback URLs for self-hosted private-network deployments.
func (c StoreConfig) ValidateEnvWithTransport(isDev, allowPrivateHTTP bool) error {
	return c.validate(isDev, allowPrivateHTTP)
}

func (c StoreConfig) validate(isDev, allowPrivateHTTP bool) error {
	driver := c.EffectiveDriver()
	switch driver {
	case DriverNone:
		return c.validateNoneDriver()
	case DriverLocal:
		return c.validateLocalDriver(isDev, allowPrivateHTTP)
	case DriverS3:
		return c.validateS3Driver(isDev, allowPrivateHTTP)
	default:
		return fmt.Errorf("storage: unsupported driver %q (must be %q, %q, or %q)", c.Driver, DriverNone, DriverLocal, DriverS3)
	}
}

func (c StoreConfig) validateNoneDriver() error {
	var errs []error
	if hasLocalSettings(c.Local) {
		errs = append(errs, errors.New("storage: local.dir must not be configured when driver is none"))
	}
	if hasS3Settings(c.S3) {
		errs = append(errs, errors.New("storage: s3 settings must not be configured when driver is none"))
	}
	if strings.TrimSpace(c.PublicBaseURL) != "" || hasControlChars(c.PublicBaseURL) {
		errs = append(errs, errors.New("storage: public_base_url must not be configured when driver is none"))
	}
	resolved := c.Resolve()
	appendStoreLimitErrors(&errs, resolved.MaxUploadBytes, resolved.AllowedContentTypes)
	return errors.Join(errs...)
}

func (c StoreConfig) validateLocalDriver(isDev, allowPrivateHTTP bool) error {
	var errs []error
	if hasS3Settings(c.S3) {
		errs = append(errs, errors.New("storage: s3 settings must not be configured when driver is local"))
	}
	appendLocalDirErrors(&errs, c.Local.Dir)
	appendStoreLimitErrors(&errs, c.MaxUploadBytes, c.AllowedContentTypes)
	appendPublicBaseURLErrors(&errs, c.PublicBaseURL, isDev, allowPrivateHTTP)
	return errors.Join(errs...)
}

func (c StoreConfig) validateS3Driver(isDev, allowPrivateHTTP bool) error {
	var errs []error
	if hasLocalSettings(c.Local) {
		errs = append(errs, errors.New("storage: local.dir must not be configured when driver is s3"))
	}
	s3Cfg := c.toS3Config()
	if err := s3Cfg.Validate(); err != nil {
		errs = append(errs, err)
	}
	if !isDev {
		if !allowPrivateHTTP {
			s3Cfg.appendNonDevEndpointErrors(&errs)
		}
		s3Cfg.appendNonDevCredentialErrors(&errs)
	}
	appendPublicBaseURLErrors(&errs, c.PublicBaseURL, isDev, allowPrivateHTTP)
	return errors.Join(errs...)
}

func (c StoreConfig) hasDriverSettings() bool {
	return hasLocalSettings(c.Local) ||
		hasS3Settings(c.S3) ||
		strings.TrimSpace(c.PublicBaseURL) != "" ||
		hasControlChars(c.PublicBaseURL)
}

func (c StoreConfig) toS3Config() Config {
	return Config{
		Endpoint:            c.S3.Endpoint,
		Region:              c.S3.Region,
		Bucket:              c.S3.Bucket,
		AccessKeyID:         c.S3.AccessKeyID,
		SecretAccessKey:     c.S3.SecretAccessKey,
		UsePathStyle:        c.S3.UsePathStyle,
		DefaultPresignTTL:   defaultPresignTTL,
		MaxPresignTTL:       defaultMaxPresignTTL,
		MaxUploadBytes:      c.MaxUploadBytes,
		AllowedContentTypes: c.AllowedContentTypes,
		HTTP:                c.S3.HTTP,
	}
}

func hasLocalSettings(local LocalConfig) bool {
	return strings.TrimSpace(local.Dir) != "" || hasControlChars(local.Dir)
}

func hasS3Settings(s3 S3StoreConfig) bool {
	region := strings.TrimSpace(s3.Region)
	httpSet := s3.HTTP != (httpclient.Config{}) && s3.HTTP != httpclient.DefaultTrustedConfig()
	return strings.TrimSpace(s3.Endpoint) != "" ||
		hasControlChars(s3.Endpoint) ||
		strings.TrimSpace(s3.Bucket) != "" ||
		hasControlChars(s3.Bucket) ||
		strings.TrimSpace(s3.AccessKeyID) != "" ||
		hasControlChars(s3.AccessKeyID) ||
		strings.TrimSpace(s3.SecretAccessKey.ExposeSecret()) != "" ||
		hasControlChars(s3.SecretAccessKey.ExposeSecret()) ||
		s3.UsePathStyle ||
		hasControlChars(s3.Region) ||
		(region != "" && region != defaultRegion) ||
		httpSet
}

func appendLocalDirErrors(errs *[]error, rawDir string) {
	if !utf8.ValidString(rawDir) || hasControlChars(rawDir) {
		*errs = append(*errs, errors.New("storage: local.dir must be valid UTF-8 without control characters"))
		return
	}
	if strings.TrimSpace(rawDir) == "" {
		*errs = append(*errs, errors.New("storage: local.dir is required when driver is local"))
	}
}

func appendStoreLimitErrors(errs *[]error, maxUploadBytes int64, allowedContentTypes []string) {
	if maxUploadBytes <= 0 {
		*errs = append(*errs, errors.New("storage: max_upload_bytes must be positive"))
	}
	for _, ct := range allowedContentTypes {
		if hasControlChars(ct) {
			*errs = append(*errs, fmt.Errorf("storage: invalid allowed_content_types entry %q", ct))
			continue
		}
		norm := normalizeMediaType(ct)
		if norm == "" || !strings.ContainsRune(norm, '/') || strings.ContainsAny(norm, " \t\r\n") {
			*errs = append(*errs, fmt.Errorf("storage: invalid allowed_content_types entry %q", ct))
		}
	}
}

func appendPublicBaseURLErrors(errs *[]error, raw string, isDev, allowPrivateHTTP bool) {
	if raw == "" {
		return
	}
	if !hasControlChars(raw) && strings.TrimSpace(raw) == "" {
		return
	}
	u, err := parsePublicBaseURL(raw)
	if err != nil {
		*errs = append(*errs, err)
		return
	}
	if isDev || allowPrivateHTTP {
		return
	}
	if u.Scheme != schemeHTTPS {
		*errs = append(*errs, errors.New("storage: public_base_url must use https:// outside dev"))
	}
	if httpclient.IsLoopbackOrUnspecifiedHost(u.Hostname()) {
		*errs = append(*errs, errors.New("storage: public_base_url must not target loopback/localhost outside dev"))
	}
}

func parsePublicBaseURL(raw string) (*url.URL, error) {
	trimmed, err := sanitizePublicBaseURLInput(raw)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Opaque != "" || u.Host == "" || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") {
		return nil, fmt.Errorf("storage: invalid public_base_url %q", raw)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != schemeHTTP && scheme != schemeHTTPS {
		return nil, fmt.Errorf("storage: public_base_url must use http:// or https:// scheme, got %q", u.Scheme)
	}
	if u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("storage: public_base_url must not contain credentials, query, or fragment")
	}
	if err = validatePublicBaseURLPort(u.Port()); err != nil {
		return nil, err
	}
	u.Scheme = scheme
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	return u, nil
}

func sanitizePublicBaseURLInput(raw string) (string, error) {
	if !utf8.ValidString(raw) || hasControlChars(raw) {
		return "", errors.New("storage: public_base_url must be valid UTF-8 without control characters")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("storage: public_base_url must not be empty")
	}
	if strings.ContainsAny(trimmed, " \t\r\n?#") {
		return "", errors.New("storage: public_base_url must not contain whitespace, query, or fragment")
	}
	return trimmed, nil
}

func validatePublicBaseURLPort(rawPort string) error {
	if rawPort == "" {
		return nil
	}
	port, err := strconv.Atoi(rawPort)
	if err != nil || port < 1 || port > maxPublicBaseURLPort {
		return fmt.Errorf("storage: invalid public_base_url port %q", rawPort)
	}
	return nil
}
