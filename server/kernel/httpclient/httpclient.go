// Package httpclient provides timeout-enforced outbound HTTP clients and SSRF-safe dialers for untrusted URLs.
package httpclient

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
)

const (
	defaultTrustedTimeout             = 10 * time.Second
	defaultTrustedDialTimeout         = 3 * time.Second
	defaultTrustedKeepAlive           = 30 * time.Second
	defaultTrustedTLSHandshakeTimeout = 5 * time.Second
	defaultTrustedRespHeaderTimeout   = 10 * time.Second
	defaultTrustedIdleConnTimeout     = 90 * time.Second
	defaultTrustedMaxIdleConns        = 100
	defaultTrustedMaxIdleConnsPerHost = 20

	defaultUntrustedTimeout             = 15 * time.Second
	defaultUntrustedDialTimeout         = 5 * time.Second
	defaultUntrustedKeepAlive           = 30 * time.Second
	defaultUntrustedTLSHandshakeTimeout = 5 * time.Second
	defaultUntrustedRespHeaderTimeout   = 10 * time.Second
	defaultUntrustedIdleConnTimeout     = 30 * time.Second
	defaultUntrustedMaxIdleConns        = 64
	defaultUntrustedMaxIdleConnsPerHost = 8

	httpclientScopeName     = "github.com/felinics/memoh/v2/server/kernel/httpclient"
	metricClientTLSObserved = "http.client.tls.handshakes"
	metricUnitHandshake     = "{handshake}"
	attrTLSCurveID          = "tls.curve_id"
	schemeHTTP              = "http"
	schemeHTTPS             = "https"
	maxTCPPort              = 65535
)

var (
	errRedirectBlocked = errors.New("httpclient: redirects are disabled on untrusted client")
	errBlockedIP       = errors.New("httpclient: target IP falls within blocked private/link-local/metadata range")
)

var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),  // CGNAT / Tailscale / Pod CIDR
	netip.MustParsePrefix("127.0.0.0/8"),    // IPv4 loopback
	netip.MustParsePrefix("169.254.0.0/16"), // Cloud IMDS (169.254.169.254)
	netip.MustParsePrefix("172.16.0.0/12"),  // RFC1918
	netip.MustParsePrefix("192.0.0.0/24"),   // IETF Protocol Assignments
	netip.MustParsePrefix("192.168.0.0/16"), // RFC1918
	netip.MustParsePrefix("198.18.0.0/15"),  // Benchmarking
	netip.MustParsePrefix("::1/128"),        // IPv6 loopback
	netip.MustParsePrefix("64:ff9b::/96"),   // NAT64 well-known
	netip.MustParsePrefix("64:ff9b:1::/48"), // NAT64 local-use
	netip.MustParsePrefix("100::/64"),       // IPv6 discard-only
	netip.MustParsePrefix("2001:db8::/32"),  // IPv6 documentation
	netip.MustParsePrefix("fc00::/7"),       // ULA
	netip.MustParsePrefix("fe80::/10"),      // Link-local
}

// Config defines timeout and connection pool bounds for outbound HTTP clients.
type Config struct {
	// Timeout bounds the entire HTTP request lifecycle including redirects and body reads.
	Timeout time.Duration `json:"timeout"`
	// DialTimeout bounds TCP connection establishment.
	DialTimeout time.Duration `json:"dial_timeout"`
	// KeepAlive sets the TCP keep-alive probe interval.
	KeepAlive time.Duration `json:"keep_alive"`
	// TLSHandshakeTimeout bounds TLS handshake completion.
	TLSHandshakeTimeout time.Duration `json:"tls_handshake_timeout"`
	// ResponseHeaderTimeout bounds waiting for response headers after sending the request.
	ResponseHeaderTimeout time.Duration `json:"response_header_timeout"`
	// IdleConnTimeout bounds how long an idle keep-alive connection stays in the pool.
	IdleConnTimeout time.Duration `json:"idle_conn_timeout"`
	// MaxIdleConns limits total idle connections across all hosts.
	MaxIdleConns int `json:"max_idle_conns"`
	// MaxIdleConnsPerHost limits idle connections retained per upstream host.
	MaxIdleConnsPerHost int `json:"max_idle_conns_per_host"`
	// AllowTLS12 relaxes the minimum TLS version from TLS 1.3 to TLS 1.2 for legacy peers.
	AllowTLS12 bool `json:"allow_tls12,omitzero"`
	// DisableRedirects prevents the client from following HTTP 3xx redirects by returning http.ErrUseLastResponse.
	DisableRedirects bool `json:"disable_redirects,omitzero"`
}

type tlsObservingRoundTripper struct {
	base    http.RoundTripper
	counter metric.Int64Counter
}

// DefaultTrustedConfig returns production-safe defaults for trusted internal or first-party SaaS endpoints.
func DefaultTrustedConfig() Config {
	return Config{
		Timeout:               defaultTrustedTimeout,
		DialTimeout:           defaultTrustedDialTimeout,
		KeepAlive:             defaultTrustedKeepAlive,
		TLSHandshakeTimeout:   defaultTrustedTLSHandshakeTimeout,
		ResponseHeaderTimeout: defaultTrustedRespHeaderTimeout,
		IdleConnTimeout:       defaultTrustedIdleConnTimeout,
		MaxIdleConns:          defaultTrustedMaxIdleConns,
		MaxIdleConnsPerHost:   defaultTrustedMaxIdleConnsPerHost,
	}
}

// DefaultUntrustedConfig returns SSRF-hardened timeout and pool defaults for user-supplied URLs.
func DefaultUntrustedConfig() Config {
	return Config{
		Timeout:               defaultUntrustedTimeout,
		DialTimeout:           defaultUntrustedDialTimeout,
		KeepAlive:             defaultUntrustedKeepAlive,
		TLSHandshakeTimeout:   defaultUntrustedTLSHandshakeTimeout,
		ResponseHeaderTimeout: defaultUntrustedRespHeaderTimeout,
		IdleConnTimeout:       defaultUntrustedIdleConnTimeout,
		MaxIdleConns:          defaultUntrustedMaxIdleConns,
		MaxIdleConnsPerHost:   defaultUntrustedMaxIdleConnsPerHost,
	}
}

// NewTrusted constructs an OTel-instrumented HTTP client for trusted internal or first-party SaaS endpoints.
func NewTrusted(cfg Config, extraOpts ...otelhttp.Option) *http.Client {
	baseTransport := wrapTLSObservability(newTrustedBaseTransport(cfg))
	opts := make([]otelhttp.Option, 0, len(extraOpts)+1)
	if len(otel.GetTextMapPropagator().Fields()) == 0 {
		opts = append(opts, otelhttp.WithPropagators(propagation.TraceContext{}))
	}
	opts = append(opts, extraOpts...)
	client := &http.Client{
		Timeout:   cfg.Timeout,
		Transport: otelhttp.NewTransport(baseTransport, opts...),
	}
	if cfg.DisableRedirects {
		client.CheckRedirect = disableRedirectPolicy
	}
	return client
}

// NewExternal constructs an OTel-instrumented HTTP client for external third-party SaaS APIs
// (such as OAuth/OIDC providers, payment gateways, email APIs, or messaging APIs). It retains hardened timeouts,
// TLS, HTTP_PROXY support, and local client spans/metrics while suppressing outbound W3C traceparent
// propagation so internal trace IDs never leak to external third parties.
func NewExternal(cfg Config, extraOpts ...otelhttp.Option) *http.Client {
	baseTransport := wrapTLSObservability(newTrustedBaseTransport(cfg))
	opts := make([]otelhttp.Option, 0, len(extraOpts)+1)
	opts = append(opts, extraOpts...)
	opts = append(opts, otelhttp.WithPropagators(propagation.NewCompositeTextMapPropagator()))
	client := &http.Client{
		Timeout:   cfg.Timeout,
		Transport: otelhttp.NewTransport(baseTransport, opts...),
	}
	if cfg.DisableRedirects {
		client.CheckRedirect = disableRedirectPolicy
	}
	return client
}

// NewUntrusted constructs an SSRF-hardened, OTel-instrumented HTTP client for user-supplied URLs (BYOK, customer webhooks).
// It blocks RFC1918/loopback/CGNAT/IMDS addresses at socket connect time (defeating DNS rebinding), disables redirects,
// and suppresses outbound traceparent propagation so internal trace IDs never leak to untrusted external servers.
func NewUntrusted(cfg Config, extraOpts ...otelhttp.Option) *http.Client {
	checkRedirect := func(*http.Request, []*http.Request) error {
		return errRedirectBlocked
	}
	if cfg.DisableRedirects {
		checkRedirect = disableRedirectPolicy
	}
	return &http.Client{
		Timeout:       cfg.Timeout,
		CheckRedirect: checkRedirect,
		Transport:     wrapUntrustedTransport(wrapTLSObservability(newUntrustedBaseTransport(cfg)), extraOpts...),
	}
}

// IsBlockedIP reports whether ip falls within any loopback, private, link-local,
// multicast, unspecified, or reserved SSRF-blocked address range.
// Invalid addresses are treated as blocked (fail-closed).
func IsBlockedIP(ip netip.Addr) bool {
	if !ip.IsValid() {
		return true
	}
	addr := ip.Unmap().WithZone("")
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return true
	}
	for _, pfx := range blockedPrefixes {
		if pfx.Contains(addr) {
			return true
		}
	}
	return false
}

// IsLoopbackHost reports whether host (optionally carrying a port or IPv6 brackets)
// targets localhost, *.localhost, 127.0.0.0/8, or ::1 (including IPv4-mapped IPv6 loopback).
func IsLoopbackHost(host string) bool {
	h := normalizeHost(host)
	if h == "" {
		return false
	}
	if isLocalhostName(h) {
		return true
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		return addr.Unmap().IsLoopback()
	}
	return false
}

// IsLoopbackOrUnspecifiedHost reports whether host (optionally carrying a port or IPv6 brackets)
// targets localhost, *.localhost, a loopback IP (127.0.0.0/8 or ::1), or an unspecified address
// (0.0.0.0 or ::, including IPv4-mapped IPv6 forms).
func IsLoopbackOrUnspecifiedHost(host string) bool {
	h := normalizeHost(host)
	if h == "" {
		return false
	}
	if isLocalhostName(h) {
		return true
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		unmapped := addr.Unmap()
		return unmapped.IsLoopback() || unmapped.IsUnspecified()
	}
	return false
}

// ValidateExternalURL verifies that rawURL is a well-formed external HTTP(S) URL without userinfo.
// When allowInsecureDev is false, it requires the https scheme and rejects loopback hosts and
// SSRF-blocked IP literals; when allowInsecureDev is true, both http and https schemes are allowed.
func ValidateExternalURL(rawURL string, allowInsecureDev bool) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return errors.New("httpclient: external URL is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Opaque != "" || u.User != nil || u.Host == "" || u.Hostname() == "" {
		return errors.New("httpclient: invalid external URL")
	}
	if err := validateExternalURLScheme(u.Scheme, allowInsecureDev); err != nil {
		return err
	}
	if err := validateURLPort(u.Port()); err != nil {
		return err
	}
	if allowInsecureDev {
		return nil
	}
	host := u.Hostname()
	if IsLoopbackHost(host) {
		return errors.New("httpclient: external URL must not target loopback host")
	}
	if addr, parseErr := netip.ParseAddr(host); parseErr == nil && IsBlockedIP(addr) {
		return errors.New("httpclient: external URL must not target blocked IP address")
	}
	return nil
}

// Validate enforces positive outbound HTTP timeouts and sane idle connection pool bounds.
func (c Config) Validate() error {
	var errs []error
	if c.Timeout <= 0 {
		errs = append(errs, errors.New("httpclient: timeout must be positive"))
	}
	if c.DialTimeout <= 0 {
		errs = append(errs, errors.New("httpclient: dial_timeout must be positive"))
	}
	if c.KeepAlive <= 0 {
		errs = append(errs, errors.New("httpclient: keep_alive must be positive"))
	}
	if c.TLSHandshakeTimeout <= 0 {
		errs = append(errs, errors.New("httpclient: tls_handshake_timeout must be positive"))
	}
	if c.ResponseHeaderTimeout <= 0 {
		errs = append(errs, errors.New("httpclient: response_header_timeout must be positive"))
	}
	if c.IdleConnTimeout <= 0 {
		errs = append(errs, errors.New("httpclient: idle_conn_timeout must be positive"))
	}
	if c.MaxIdleConns < 1 {
		errs = append(errs, errors.New("httpclient: max_idle_conns must be >= 1"))
	}
	if c.MaxIdleConnsPerHost < 1 || c.MaxIdleConnsPerHost > c.MaxIdleConns {
		errs = append(errs, errors.New("httpclient: max_idle_conns_per_host must be between 1 and max_idle_conns"))
	}
	return errors.Join(errs...)
}

func newTrustedBaseTransport(cfg Config) *http.Transport {
	dialer := &net.Dialer{
		Timeout:   cfg.DialTimeout,
		KeepAlive: cfg.KeepAlive,
	}
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		TLSClientConfig:       outboundTLSConfig(cfg),
		MaxIdleConns:          cfg.MaxIdleConns,
		MaxIdleConnsPerHost:   cfg.MaxIdleConnsPerHost,
		IdleConnTimeout:       cfg.IdleConnTimeout,
		TLSHandshakeTimeout:   cfg.TLSHandshakeTimeout,
		ResponseHeaderTimeout: cfg.ResponseHeaderTimeout,
	}
}

func newUntrustedBaseTransport(cfg Config) *http.Transport {
	dialer := &net.Dialer{
		Timeout:   cfg.DialTimeout,
		KeepAlive: cfg.KeepAlive,
		Control:   ssrfDialControl,
	}
	return &http.Transport{
		Proxy:                 nil, // Never honor HTTP_PROXY for untrusted egress.
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		TLSClientConfig:       outboundTLSConfig(cfg),
		MaxIdleConns:          cfg.MaxIdleConns,
		MaxIdleConnsPerHost:   cfg.MaxIdleConnsPerHost,
		IdleConnTimeout:       cfg.IdleConnTimeout,
		TLSHandshakeTimeout:   cfg.TLSHandshakeTimeout,
		ResponseHeaderTimeout: cfg.ResponseHeaderTimeout,
	}
}

func outboundTLSConfig(cfg Config) *tls.Config {
	return kcrypto.OutboundTLSConfig(kcrypto.TLSOptions{
		AllowTLS12: cfg.AllowTLS12,
	})
}

func wrapTLSObservability(base http.RoundTripper) http.RoundTripper {
	counter, err := otel.GetMeterProvider().Meter(httpclientScopeName).Int64Counter(
		metricClientTLSObserved,
		metric.WithUnit(metricUnitHandshake),
		metric.WithDescription("Count of outbound HTTPS requests observed by negotiated TLS key exchange curve."),
	)
	if err != nil {
		otel.Handle(fmt.Errorf("httpclient: create tls handshake counter: %w", err))
	}
	return &tlsObservingRoundTripper{
		base:    base,
		counter: counter,
	}
}

func (t *tlsObservingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil || resp.TLS == nil {
		return resp, err
	}
	curve := resp.TLS.CurveID.String()
	if curve != "" {
		if span := trace.SpanFromContext(req.Context()); span.IsRecording() {
			span.SetAttributes(attribute.String(attrTLSCurveID, curve))
		}
		if t.counter != nil {
			t.counter.Add(req.Context(), 1, metric.WithAttributes(attribute.String(attrTLSCurveID, curve)))
		}
	}
	return resp, nil
}

func wrapUntrustedTransport(base http.RoundTripper, extraOpts ...otelhttp.Option) http.RoundTripper {
	// Empty composite propagator records local client spans & metrics without leaking internal traceparent headers.
	opts := make([]otelhttp.Option, 0, len(extraOpts)+1)
	opts = append(opts, extraOpts...)
	opts = append(opts, otelhttp.WithPropagators(propagation.NewCompositeTextMapPropagator()))
	return otelhttp.NewTransport(base, opts...)
}

func disableRedirectPolicy(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func normalizeHost(host string) string {
	h := strings.TrimSpace(host)
	if h == "" {
		return ""
	}
	if splitHost, _, err := net.SplitHostPort(h); err == nil {
		h = splitHost
	}
	h = strings.TrimSpace(h)
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	return strings.ToLower(strings.TrimSuffix(h, "."))
}

func isLocalhostName(host string) bool {
	return host == "localhost" || strings.HasSuffix(host, ".localhost")
}

func validateExternalURLScheme(rawScheme string, allowInsecureDev bool) error {
	switch strings.ToLower(rawScheme) {
	case schemeHTTPS:
		return nil
	case schemeHTTP:
		if allowInsecureDev {
			return nil
		}
		return errors.New("httpclient: external URL must use https")
	default:
		if allowInsecureDev {
			return errors.New("httpclient: external URL must use http or https")
		}
		return errors.New("httpclient: external URL must use https")
	}
}

func validateURLPort(rawPort string) error {
	if rawPort == "" {
		return nil
	}
	port, err := strconv.Atoi(rawPort)
	if err != nil || port < 1 || port > maxTCPPort {
		return errors.New("httpclient: invalid external URL port")
	}
	return nil
}

func ssrfDialControl(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("httpclient: invalid dial address %q: %w", address, err)
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("httpclient: non-IP dial address %q: %w", host, err)
	}
	if IsBlockedIP(addr) {
		return fmt.Errorf("%w: %s", errBlockedIP, addr.Unmap())
	}
	return nil
}
