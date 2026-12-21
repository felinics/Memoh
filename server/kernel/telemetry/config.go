package telemetry

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"unicode"

	"github.com/getsentry/sentry-go"

	"github.com/felinics/memoh/v2/server/kernel/config"
)

const (
	defaultLogLevel         = "info"
	defaultLogFormat        = "json"
	defaultTraceSampleRatio = 0.1
	defaultSentrySampleRate = 1.0

	logLevelDebug = "debug"
	logLevelInfo  = "info"
	logLevelWarn  = "warn"
	logLevelError = "error"

	logFormatJSON = "json"
	logFormatText = "text"

	envOTELSDKDisabled                     = "OTEL_SDK_DISABLED"
	envOTELServiceName                     = "OTEL_SERVICE_NAME"
	envOTELExporterTracesEP                = "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"
	envOTELExporterBaseEP                  = "OTEL_EXPORTER_OTLP_ENDPOINT"
	envOTELExporterTracesInsec             = "OTEL_EXPORTER_OTLP_TRACES_INSECURE"
	envOTELExporterInsec                   = "OTEL_EXPORTER_OTLP_INSECURE"
	envOTELTracesSamplerArg                = "OTEL_TRACES_SAMPLER_ARG"
	envSentryDSN                           = "SENTRY_DSN"
	envSentryClientDSN                     = "SENTRY_CLIENT_DSN"
	envSentryClientTunnel                  = "SENTRY_CLIENT_TUNNEL"
	envSentryEnvironment                   = "SENTRY_ENVIRONMENT"
	envSentryRelease                       = "SENTRY_RELEASE"
	envSentryClientReplaySessionSampleRate = "SENTRY_CLIENT_REPLAY_SESSION_SAMPLE_RATE"
	envSentryClientReplayOnErrorSampleRate = "SENTRY_CLIENT_REPLAY_ON_ERROR_SAMPLE_RATE"
	buildInfoVCSRevisionKey                = "vcs.revision"

	schemeHTTP        = "http"
	schemeHTTPS       = "https"
	schemePrefixHTTP  = "http://"
	schemePrefixHTTPS = "https://"
	otlpTracesPath    = "/v1/traces"
	otlpMetricsPath   = "/v1/metrics"

	maxTunnelHostLength = 253
	minTunnelPort       = 1
	maxTunnelPort       = 65535
)

var (
	validTunnelHostLabelPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
	tunnelDigitsOnlyPattern     = regexp.MustCompile(`^[0-9]+$`)
)

// Config defines structured logging and OpenTelemetry collector export settings for a process.
type Config struct {
	// ServiceName identifies the emitting service in logs, traces, and metrics.
	ServiceName string `json:"service_name"`
	// Environment identifies the deployment environment (for example local, staging, or prod).
	Environment string `json:"environment,omitzero"`
	// InstanceID overrides the unique service instance identifier reported to OpenTelemetry.
	InstanceID string `json:"instance_id,omitzero"`
	// LogLevel sets the minimum structured log level (debug, info, warn, or error).
	LogLevel string `json:"log_level" doc:"Minimum structured log level (debug, info, warn, or error)" schema:"enum=debug|info|warn|error"`
	// LogFormat selects the structured log encoder (json or text).
	LogFormat string `json:"log_format" doc:"Structured log encoder format (json or text)" schema:"enum=json|text"`
	// AddSource includes caller file and line metadata in emitted log records.
	AddSource bool `json:"add_source,omitzero"`
	// OTLPEndpoint specifies the base OTLP HTTP collector endpoint when telemetry export is enabled.
	OTLPEndpoint string `json:"otlp_endpoint,omitzero"`
	// OTLPInsecure permits plaintext HTTP OTLP export instead of HTTPS.
	OTLPInsecure bool `json:"otlp_insecure,omitzero"`
	// TraceSampleRatio sets the head-based trace sampling ratio in [0, 1].
	TraceSampleRatio float64 `json:"trace_sample_ratio"`
	// SentryDSN configures the private Sentry-compatible DSN for backend error and panic capture.
	SentryDSN config.Secret `json:"sentry_dsn,omitzero" doc:"Optional private Sentry DSN for backend error and panic capture"`
	// ClientSentryDSN configures the public Sentry-compatible DSN advertised via SiteService.GetSiteMeta.
	ClientSentryDSN string `json:"client_sentry_dsn,omitzero" doc:"Optional public Sentry DSN advertised to browser and desktop clients"`
	// ClientSentryTunnel configures an optional same-origin path or HTTPS tunnel URL for browser error-tracking envelopes.
	ClientSentryTunnel string `json:"client_sentry_tunnel,omitzero" doc:"Optional same-origin path or HTTPS tunnel URL for browser error-tracking envelopes"`
	// SentryEnvironment overrides the deployment environment reported to Sentry.
	SentryEnvironment string `json:"sentry_environment,omitzero" doc:"Optional Sentry deployment environment override (defaults to telemetry.environment)"`
	// SentryRelease overrides the application release reported to Sentry (defaults to VCS revision).
	SentryRelease string `json:"sentry_release,omitzero" doc:"Optional Sentry release identifier override (defaults to build VCS revision)"`
	// SentrySampleRate sets the backend error event sampling ratio in [0, 1].
	SentrySampleRate float64 `json:"sentry_sample_rate,omitzero" doc:"Sentry backend error event sample rate in [0, 1]"`
	// ClientReplaySessionSampleRate sets the client session replay sampling ratio in [0, 1] (0 disables session replay).
	ClientReplaySessionSampleRate float64 `json:"client_replay_session_sample_rate,omitzero" doc:"Optional client session replay sample rate in [0, 1] (0 disables replay)"`
	// ClientReplayOnErrorSampleRate sets the client error-triggered replay sampling ratio in [0, 1] (0 disables replay on error).
	ClientReplayOnErrorSampleRate float64 `json:"client_replay_on_error_sample_rate,omitzero" doc:"Optional client error-triggered replay sample rate in [0, 1] (0 disables replay on error)"`
	// SentryCaptureDependencyErrors controls whether HTTP 503 KindDependency errors are sent to Sentry.
	SentryCaptureDependencyErrors bool `json:"sentry_capture_dependency_errors,omitzero" doc:"Whether HTTP 503 dependency outage errors are reported to Sentry"`
}

// DefaultConfig returns production-safe logging and trace sampling defaults for serviceName.
func DefaultConfig(serviceName string) Config {
	return Config{
		ServiceName:      serviceName,
		LogLevel:         defaultLogLevel,
		LogFormat:        defaultLogFormat,
		TraceSampleRatio: defaultTraceSampleRatio,
		SentrySampleRate: defaultSentrySampleRate,
	}
}

// ApplyStandardOTelEnv overlays standard OpenTelemetry operator/collector environment variables
// onto cfg and reports whether OTEL_SDK_DISABLED=true is set.
func ApplyStandardOTelEnv(cfg Config) (Config, bool) {
	effective := cfg
	var sdkDisabled bool

	if rawDisabled := strings.TrimSpace(os.Getenv(envOTELSDKDisabled)); strings.EqualFold(rawDisabled, "true") {
		sdkDisabled = true
	}

	if svcName := strings.TrimSpace(os.Getenv(envOTELServiceName)); svcName != "" {
		effective.ServiceName = svcName
	}

	envEndpoint := applyOTLPEnvEndpoint(&effective)
	explicitInsecureSet := applyOTLPEnvInsecure(&effective)

	if envEndpoint != "" && !explicitInsecureSet {
		lowerEP := strings.ToLower(envEndpoint)
		switch {
		case strings.HasPrefix(lowerEP, schemePrefixHTTP):
			effective.OTLPInsecure = true
		case strings.HasPrefix(lowerEP, schemePrefixHTTPS):
			effective.OTLPInsecure = false
		}
	}

	if rawSamplerArg := strings.TrimSpace(os.Getenv(envOTELTracesSamplerArg)); rawSamplerArg != "" {
		if ratio, err := strconv.ParseFloat(rawSamplerArg, 64); err == nil && !math.IsNaN(ratio) && !math.IsInf(ratio, 0) && ratio >= 0 && ratio <= 1 {
			effective.TraceSampleRatio = ratio
		}
	}

	applySentryEnv(&effective)

	return effective, sdkDisabled
}

// Validate enforces telemetry log level, format, OTLP endpoint, trace sample ratio, and Sentry bounds.
func (c Config) Validate() error {
	var errs []error
	if strings.TrimSpace(c.ServiceName) == "" {
		errs = append(errs, errors.New("telemetry: service_name is required"))
	}
	if _, ok := parseLogLevel(c.LogLevel); !ok {
		errs = append(errs, fmt.Errorf("telemetry: unsupported log_level %q (want debug|info|warn|error)", c.LogLevel))
	}
	switch strings.ToLower(strings.TrimSpace(c.LogFormat)) {
	case logFormatJSON, logFormatText:
	default:
		errs = append(errs, fmt.Errorf("telemetry: unsupported log_format %q (want json|text)", c.LogFormat))
	}
	if math.IsNaN(c.TraceSampleRatio) || c.TraceSampleRatio < 0 || c.TraceSampleRatio > 1 {
		errs = append(errs, errors.New("telemetry: trace_sample_rate must be in [0, 1]"))
	}
	errs = append(errs, c.validateSentry()...)
	endpoint := strings.TrimSpace(c.OTLPEndpoint)
	if endpoint == "" && c.OTLPInsecure {
		errs = append(errs, errors.New("telemetry: otlp_insecure requires otlp_endpoint"))
	}
	if endpoint != "" {
		if _, err := resolveOTLPURL(endpoint, c.OTLPInsecure); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ValidateSentryDSN verifies that a non-empty string parses as a valid Sentry-compatible DSN.
func ValidateSentryDSN(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	_, err := sentry.NewDsn(trimmed)
	return err
}

// ValidateSentryTunnel verifies that a non-empty string is either a clean same-origin
// relative path starting with a single "/" or an absolute https:// URL without userinfo,
// query string, fragment, whitespace, control characters, or backslashes.
func ValidateSentryTunnel(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	if strings.ContainsFunc(trimmed, isSpaceOrControl) {
		return errors.New("tunnel must not contain whitespace or control characters")
	}
	if strings.ContainsAny(trimmed, "?#\\") {
		return errors.New("tunnel must not contain query, fragment, or backslash characters")
	}
	if strings.HasPrefix(trimmed, "/") {
		return validateRelativeSentryTunnel(trimmed)
	}
	return validateAbsoluteSentryTunnel(trimmed)
}

func isSpaceOrControl(r rune) bool {
	return unicode.IsSpace(r) || unicode.IsControl(r)
}

func validateRelativeSentryTunnel(trimmed string) error {
	if strings.HasPrefix(trimmed, "//") {
		return errors.New("relative tunnel path must start with a single '/'")
	}
	if strings.Contains(trimmed, "://") {
		return errors.New("relative tunnel path must not contain a URL scheme")
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil {
		return fmt.Errorf("invalid relative tunnel path %q", trimmed)
	}
	return nil
}

func validateAbsoluteSentryTunnel(trimmed string) error {
	u, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("invalid tunnel URL: %w", err)
	}
	if !strings.EqualFold(u.Scheme, schemeHTTPS) || u.Opaque != "" {
		return errors.New("tunnel must be a relative path starting with '/' or an https:// URL")
	}
	if u.User != nil {
		return errors.New("tunnel URL must not include userinfo")
	}
	if err := validateTunnelHostAndPort(u); err != nil {
		return err
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return errors.New("tunnel URL must not contain query or fragment components")
	}
	return nil
}

func validateTunnelHostAndPort(u *url.URL) error {
	if strings.HasSuffix(u.Host, ":") {
		return errors.New("tunnel URL port must not be empty")
	}
	if portStr := u.Port(); portStr != "" {
		port, err := strconv.Atoi(portStr)
		if err != nil || !tunnelDigitsOnlyPattern.MatchString(portStr) || port < minTunnelPort || port > maxTunnelPort {
			return fmt.Errorf("tunnel URL port %q must be in [%d, %d]", portStr, minTunnelPort, maxTunnelPort)
		}
	}
	host := u.Hostname()
	if host == "" {
		return errors.New("tunnel URL must include a non-empty host")
	}
	if strings.HasPrefix(u.Host, "[") {
		addr, err := netip.ParseAddr(host)
		if err != nil || !addr.Is6() || addr.Zone() != "" {
			return fmt.Errorf("tunnel URL contains invalid IPv6 host %q", host)
		}
		return nil
	}
	return validateTunnelDNSOrIPv4Host(host)
}

func validateTunnelDNSOrIPv4Host(host string) error {
	if len(host) > maxTunnelHostLength {
		return fmt.Errorf("tunnel URL host %q exceeds maximum length", host)
	}
	var lastLabel string
	for label := range strings.SplitSeq(host, ".") {
		if !validTunnelHostLabelPattern.MatchString(label) {
			return fmt.Errorf("tunnel URL contains invalid host %q", host)
		}
		lastLabel = label
	}
	if tunnelDigitsOnlyPattern.MatchString(lastLabel) {
		addr, err := netip.ParseAddr(host)
		if err != nil || !addr.Is4() {
			return fmt.Errorf("tunnel URL contains invalid IPv4 host %q", host)
		}
	}
	return nil
}

func (c Config) validateSentry() []error {
	var errs []error
	if !isValidSampleRate(c.SentrySampleRate) {
		errs = append(errs, errors.New("telemetry: sentry_sample_rate must be in [0, 1]"))
	}
	if !isValidSampleRate(c.ClientReplaySessionSampleRate) {
		errs = append(errs, errors.New("telemetry: client_replay_session_sample_rate must be in [0, 1]"))
	}
	if !isValidSampleRate(c.ClientReplayOnErrorSampleRate) {
		errs = append(errs, errors.New("telemetry: client_replay_on_error_sample_rate must be in [0, 1]"))
	}
	if err := ValidateSentryDSN(c.SentryDSN.ExposeSecret()); err != nil {
		errs = append(errs, fmt.Errorf("telemetry: invalid sentry_dsn: %w", err))
	}
	if err := ValidateSentryDSN(c.ClientSentryDSN); err != nil {
		errs = append(errs, fmt.Errorf("telemetry: invalid client_sentry_dsn: %w", err))
	}
	if err := ValidateSentryTunnel(c.ClientSentryTunnel); err != nil {
		errs = append(errs, fmt.Errorf("telemetry: invalid client_sentry_tunnel: %w", err))
	}
	return errs
}

func isValidSampleRate(rate float64) bool {
	return !math.IsNaN(rate) && !math.IsInf(rate, 0) && rate >= 0 && rate <= 1
}

func applySentryEnv(effective *Config) {
	if rawDSN := strings.TrimSpace(os.Getenv(envSentryDSN)); rawDSN != "" {
		effective.SentryDSN = config.NewSecret(rawDSN)
	}
	if rawClientDSN := strings.TrimSpace(os.Getenv(envSentryClientDSN)); rawClientDSN != "" {
		effective.ClientSentryDSN = rawClientDSN
	}
	if rawClientTunnel := strings.TrimSpace(os.Getenv(envSentryClientTunnel)); rawClientTunnel != "" {
		effective.ClientSentryTunnel = rawClientTunnel
	}
	if rawEnv := strings.TrimSpace(os.Getenv(envSentryEnvironment)); rawEnv != "" {
		effective.SentryEnvironment = rawEnv
	}
	if rawRelease := strings.TrimSpace(os.Getenv(envSentryRelease)); rawRelease != "" {
		effective.SentryRelease = rawRelease
	}
	if rawRate := strings.TrimSpace(os.Getenv(envSentryClientReplaySessionSampleRate)); rawRate != "" {
		if rate, err := strconv.ParseFloat(rawRate, 64); err == nil && isValidSampleRate(rate) {
			effective.ClientReplaySessionSampleRate = rate
		}
	}
	if rawRate := strings.TrimSpace(os.Getenv(envSentryClientReplayOnErrorSampleRate)); rawRate != "" {
		if rate, err := strconv.ParseFloat(rawRate, 64); err == nil && isValidSampleRate(rate) {
			effective.ClientReplayOnErrorSampleRate = rate
		}
	}
	if strings.TrimSpace(effective.SentryRelease) == "" {
		effective.SentryRelease = readVCSRevision()
	}
}

func readVCSRevision() string {
	info, ok := debug.ReadBuildInfo()
	if !ok || info == nil {
		return ""
	}
	for _, s := range info.Settings {
		if s.Key == buildInfoVCSRevisionKey && strings.TrimSpace(s.Value) != "" {
			return strings.TrimSpace(s.Value)
		}
	}
	return ""
}

func applyOTLPEnvEndpoint(effective *Config) string {
	var envEndpoint string
	if tracesEP := strings.TrimSpace(os.Getenv(envOTELExporterTracesEP)); tracesEP != "" {
		envEndpoint = stripSignalPathSuffix(tracesEP, otlpTracesPath)
	} else if baseEP := strings.TrimSpace(os.Getenv(envOTELExporterBaseEP)); baseEP != "" {
		envEndpoint = baseEP
	}
	if envEndpoint != "" {
		effective.OTLPEndpoint = envEndpoint
	}
	return envEndpoint
}

func applyOTLPEnvInsecure(effective *Config) bool {
	rawInsec := strings.TrimSpace(os.Getenv(envOTELExporterTracesInsec))
	if rawInsec == "" {
		rawInsec = strings.TrimSpace(os.Getenv(envOTELExporterInsec))
	}
	if rawInsec == "" {
		return false
	}
	parsed, err := strconv.ParseBool(rawInsec)
	if err != nil {
		return false
	}
	if strings.TrimSpace(effective.OTLPEndpoint) != "" {
		effective.OTLPInsecure = parsed
	}
	return true
}

func stripSignalPathSuffix(rawURL, suffix string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(rawURL), "/")
	if strings.HasSuffix(strings.ToLower(trimmed), suffix) {
		return trimmed[:len(trimmed)-len(suffix)]
	}
	return rawURL
}

func parseLogLevel(raw string) (slog.Level, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case logLevelDebug:
		return slog.LevelDebug, true
	case logLevelInfo:
		return slog.LevelInfo, true
	case logLevelWarn:
		return slog.LevelWarn, true
	case logLevelError:
		return slog.LevelError, true
	default:
		return slog.LevelInfo, false
	}
}

func resolveOTLPURL(rawEndpoint string, insecure bool) (string, error) {
	trimmed := strings.TrimSpace(rawEndpoint)
	if strings.Contains(trimmed, "://") {
		u, err := url.Parse(trimmed)
		if err != nil || u.Host == "" {
			return "", fmt.Errorf("telemetry: invalid otlp_endpoint %q", rawEndpoint)
		}
		switch u.Scheme {
		case schemeHTTP:
			if !insecure {
				return "", errors.New("telemetry: http:// otlp_endpoint requires otlp_insecure=true")
			}
		case schemeHTTPS:
			if insecure {
				return "", errors.New("telemetry: https:// otlp_endpoint conflicts with otlp_insecure=true")
			}
		default:
			return "", fmt.Errorf("telemetry: unsupported otlp_endpoint scheme %q", u.Scheme)
		}
		return u.String(), nil
	}
	scheme := schemeHTTPS
	if insecure {
		scheme = schemeHTTP
	}
	u, err := url.Parse(scheme + "://" + trimmed)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("telemetry: invalid otlp_endpoint %q", rawEndpoint)
	}
	return u.String(), nil
}
