package telemetry

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// Approved non-PII OpenTelemetry correlation attribute keys.
const (
	// AttrTenantID records the active tenant identifier on spans.
	AttrTenantID = "tenant.id"
	// AttrActorID records the authenticated actor identifier on spans.
	AttrActorID = "actor.id"
	// AttrAuthPlane records the physical authentication plane on spans.
	AttrAuthPlane = "auth.plane"
	// AttrRequestID records the authoritative req_ request correlation identifier on spans.
	AttrRequestID = "request.id"
	// AttrUpstreamRequestID records a trusted reverse-proxy request identifier when distinct from the minted req_ ID.
	AttrUpstreamRequestID = "upstream.request.id"
	// AttrWebhookProvider records the upstream webhook provider name on spans.
	AttrWebhookProvider = "webhook.provider"

	telemetryTracerName = "kernel/telemetry"
	attrKeyHTTPRoute    = "http.route"
	attrKeyURLFull      = "url.full"
	attrKeyURLPath      = "url.path"
	attrKeyURLQuery     = "url.query"
	attrKeyPgxSQLState  = "pgx.sql_state"
	attrKeyPgxRowsAff   = "pgx.rows_affected"
	redactedQueryValue  = "REDACTED"
)

var defaultAllowlistedAttrPrefixes = []string{
	"http.",
	"rpc.",
	"db.",
	"net.",
	"network.",
	"url.",
	"server.",
	"client.",
	"user_agent.",
	"otel.",
	"error.",
	"apperr.",
	"exception.",
	"feature_flag.",
	"messaging.",
	"redis.",
	"blob.",
	"events.",
	"ratelimit.",
	"tls.",
}

// PathRedactor defines a regular expression and safe replacement string used to scrub sensitive URL or text path segments.
type PathRedactor struct {
	// Pattern matches a sensitive URL path segment or inline path token to redact.
	Pattern *regexp.Regexp
	// Replacement is the safe placeholder substituted for matches of Pattern.
	Replacement string
}

// AllowlistOption customizes NewAllowlistExporter attribute allowlist prefixes and URL path redaction rules.
type AllowlistOption func(*allowlistConfig)

type (
	allowlistConfig struct {
		extraPrefixes []string
		pathRedactors []PathRedactor
	}
	allowlistPolicy struct {
		prefixes      []string
		pathRedactors []PathRedactor
	}
	suppressTracingKey struct{}
	suppressionSampler struct {
		delegate sdktrace.Sampler
	}
	allowlistSpan struct {
		sdktrace.ReadOnlySpan
		policy *allowlistPolicy
	}
	allowlistExporter struct {
		next   sdktrace.SpanExporter
		policy *allowlistPolicy
	}
)

// WithAllowlistAttrPrefixes extends the span, event, and link attribute allowlist with additional key prefixes.
func WithAllowlistAttrPrefixes(prefixes ...string) AllowlistOption {
	return func(c *allowlistConfig) {
		c.extraPrefixes = append(c.extraPrefixes, prefixes...)
	}
}

// WithAllowlistPathRedactors registers URL path redaction rules applied to exported url.path and url.full attributes.
func WithAllowlistPathRedactors(redactors ...PathRedactor) AllowlistOption {
	return func(c *allowlistConfig) {
		c.pathRedactors = append(c.pathRedactors, redactors...)
	}
}

// SuppressTracing marks ctx so any downstream span creation (including DB and Redis child spans)
// is dropped at sampling time when evaluated by NewSuppressionSampler.
func SuppressTracing(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, suppressTracingKey{}, true)
}

// IsTracingSuppressed reports whether SuppressTracing was applied to ctx.
func IsTracingSuppressed(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	suppressed, _ := ctx.Value(suppressTracingKey{}).(bool)
	return suppressed
}

// NewSuppressionSampler wraps delegate so spans started under a SuppressTracing context
// always return sdktrace.Drop before consulting delegate.
func NewSuppressionSampler(delegate sdktrace.Sampler) sdktrace.Sampler {
	if delegate == nil {
		delegate = sdktrace.AlwaysSample()
	}
	return suppressionSampler{delegate: delegate}
}

// StartLinkedRootSpan starts a fresh root trace span (trace.WithNewRoot) and links back to
// remoteParent and/or any active span on ctx via trace.WithLinks so async background consumers
// never inherit long-lived or ambient parent TraceIDs.
func StartLinkedRootSpan(
	ctx context.Context,
	tracer trace.Tracer,
	spanName string,
	remoteParent trace.SpanContext,
	opts ...trace.SpanStartOption,
) (context.Context, trace.Span) {
	if ctx == nil {
		ctx = context.Background()
	}
	if tracer == nil {
		tracer = otel.Tracer(telemetryTracerName)
	}

	var links []trace.Link
	if remoteParent.IsValid() {
		links = append(links, trace.Link{SpanContext: remoteParent})
	}
	if ambient := trace.SpanContextFromContext(ctx); ambient.IsValid() {
		if !remoteParent.IsValid() || ambient.TraceID() != remoteParent.TraceID() || ambient.SpanID() != remoteParent.SpanID() {
			links = append(links, trace.Link{SpanContext: ambient})
		}
	}

	startOpts := make([]trace.SpanStartOption, 0, len(opts)+2)
	startOpts = append(startOpts, trace.WithNewRoot())
	if len(links) > 0 {
		startOpts = append(startOpts, trace.WithLinks(links...))
	}
	startOpts = append(startOpts, opts...)
	return tracer.Start(ctx, spanName, startOpts...) //nolint:spancheck // Caller owns and ends the returned root span.
}

// NewAllowlistExporter wraps next so any span, event, or link attribute key outside the
// privacy allowlist is stripped prior to export and configured URL path tokens and query values are redacted.
func NewAllowlistExporter(next sdktrace.SpanExporter, opts ...AllowlistOption) sdktrace.SpanExporter {
	return &allowlistExporter{
		next:   next,
		policy: buildAllowlistPolicy(opts),
	}
}

func (s suppressionSampler) ShouldSample(p sdktrace.SamplingParameters) sdktrace.SamplingResult {
	if IsTracingSuppressed(p.ParentContext) {
		return sdktrace.SamplingResult{
			Decision:   sdktrace.Drop,
			Tracestate: trace.SpanContextFromContext(p.ParentContext).TraceState(),
		}
	}
	return s.delegate.ShouldSample(p)
}

func (s suppressionSampler) Description() string {
	return "SuppressionSampler{" + s.delegate.Description() + "}"
}

func buildAllowlistPolicy(opts []AllowlistOption) *allowlistPolicy {
	var cfg allowlistConfig
	for _, fn := range opts {
		if fn != nil {
			fn(&cfg)
		}
	}
	prefixes := make([]string, 0, len(defaultAllowlistedAttrPrefixes)+len(cfg.extraPrefixes))
	prefixes = append(prefixes, defaultAllowlistedAttrPrefixes...)
	for _, pfx := range sanitizeAttrPrefixes(cfg.extraPrefixes) {
		if !slices.Contains(prefixes, pfx) {
			prefixes = append(prefixes, pfx)
		}
	}
	return &allowlistPolicy{
		prefixes:      prefixes,
		pathRedactors: sanitizePathRedactors(cfg.pathRedactors),
	}
}

func buildAllowlistOptions(extraPrefixes []string, redactors []PathRedactor) []AllowlistOption {
	var opts []AllowlistOption
	if len(extraPrefixes) > 0 {
		opts = append(opts, WithAllowlistAttrPrefixes(extraPrefixes...))
	}
	if len(redactors) > 0 {
		opts = append(opts, WithAllowlistPathRedactors(redactors...))
	}
	return opts
}

func sanitizeAttrPrefixes(prefixes []string) []string {
	if len(prefixes) == 0 {
		return nil
	}
	out := make([]string, 0, len(prefixes))
	for _, raw := range prefixes {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func sanitizePathRedactors(redactors []PathRedactor) []PathRedactor {
	if len(redactors) == 0 {
		return nil
	}
	out := make([]PathRedactor, 0, len(redactors))
	for _, r := range redactors {
		if r.Pattern != nil {
			out = append(out, r)
		}
	}
	return out
}

func (p *allowlistPolicy) effectivePrefixes() []string {
	if p == nil || len(p.prefixes) == 0 {
		return defaultAllowlistedAttrPrefixes
	}
	return p.prefixes
}

func (p *allowlistPolicy) effectiveRedactors() []PathRedactor {
	if p == nil {
		return nil
	}
	return p.pathRedactors
}

// Exported spans may contain only infrastructure attributes and approved non-PII correlation keys.
func isAllowlistedAttrKey(key attribute.Key, prefixes []string) bool {
	k := string(key)
	switch k {
	case AttrTenantID, AttrActorID, AttrAuthPlane, AttrRequestID, AttrUpstreamRequestID, AttrWebhookProvider, attrKeyPgxSQLState, attrKeyPgxRowsAff:
		return true
	}
	for _, pfx := range prefixes {
		if strings.HasPrefix(k, pfx) {
			return true
		}
	}
	return false
}

func filterAllowlistedAttrs(attrs []attribute.KeyValue, policy *allowlistPolicy) ([]attribute.KeyValue, int) {
	if len(attrs) == 0 {
		return nil, 0
	}
	prefixes := policy.effectivePrefixes()
	redactors := policy.effectiveRedactors()
	routeTemplate := findParameterizedRoute(attrs)
	kept := make([]attribute.KeyValue, 0, len(attrs))
	dropped := 0
	for _, kv := range attrs {
		if !isAllowlistedAttrKey(kv.Key, prefixes) {
			dropped++
			continue
		}
		kept = append(kept, sanitizeAllowlistedAttr(kv, routeTemplate, redactors))
	}
	return kept, dropped
}

func findParameterizedRoute(attrs []attribute.KeyValue) string {
	for _, kv := range attrs {
		if kv.Key == attrKeyHTTPRoute && kv.Value.Type() == attribute.STRING {
			if route := kv.Value.AsString(); strings.Contains(route, "{") {
				return route
			}
			return ""
		}
	}
	return ""
}

func sanitizeAllowlistedAttr(kv attribute.KeyValue, routeTemplate string, redactors []PathRedactor) attribute.KeyValue {
	if kv.Value.Type() != attribute.STRING {
		return kv
	}
	switch kv.Key {
	case attrKeyURLPath:
		if routeTemplate != "" {
			return attribute.String(attrKeyURLPath, routeTemplate)
		}
		return attribute.String(attrKeyURLPath, scrubPathTokens(kv.Value.AsString(), redactors))
	case attrKeyURLFull:
		return attribute.String(attrKeyURLFull, scrubURLFull(kv.Value.AsString(), redactors))
	case attrKeyURLQuery:
		return attribute.String(attrKeyURLQuery, scrubURLQuery(kv.Value.AsString()))
	default:
		return kv
	}
}

func scrubPathTokens(raw string, redactors []PathRedactor) string {
	scrubbed := raw
	for _, r := range redactors {
		if r.Pattern != nil {
			scrubbed = r.Pattern.ReplaceAllString(scrubbed, r.Replacement)
		}
	}
	return scrubbed
}

func scrubURLFull(raw string, redactors []PathRedactor) string {
	beforeFrag, frag, hasFrag := strings.Cut(raw, "#")
	base, query, hasQuery := strings.Cut(beforeFrag, "?")
	base = scrubPathTokens(base, redactors)
	if hasQuery {
		base += "?" + redactQueryString(query)
	}
	if hasFrag {
		base += "#" + frag
	}
	return base
}

func scrubURLQuery(raw string) string {
	if raw == "" {
		return ""
	}
	prefix := ""
	if strings.HasPrefix(raw, "?") {
		prefix = "?"
		raw = raw[1:]
	}
	return prefix + redactQueryString(raw)
}

func redactQueryString(q string) string {
	if q == "" {
		return ""
	}
	parts := strings.Split(q, "&")
	for i, part := range parts {
		if part == "" {
			continue
		}
		if k, _, ok := strings.Cut(part, "="); ok {
			parts[i] = k + "=" + redactedQueryValue
		} else {
			parts[i] = redactedQueryValue
		}
	}
	return strings.Join(parts, "&")
}

func (s allowlistSpan) Attributes() []attribute.KeyValue {
	kept, _ := filterAllowlistedAttrs(s.ReadOnlySpan.Attributes(), s.policy)
	return kept
}

func (s allowlistSpan) DroppedAttributes() int {
	_, dropped := filterAllowlistedAttrs(s.ReadOnlySpan.Attributes(), s.policy)
	return s.ReadOnlySpan.DroppedAttributes() + dropped
}

func (s allowlistSpan) Events() []sdktrace.Event {
	orig := s.ReadOnlySpan.Events()
	if len(orig) == 0 {
		return nil
	}
	out := make([]sdktrace.Event, len(orig))
	for i, ev := range orig {
		kept, dropped := filterAllowlistedAttrs(ev.Attributes, s.policy)
		out[i] = sdktrace.Event{
			Name:                  ev.Name,
			Attributes:            kept,
			DroppedAttributeCount: ev.DroppedAttributeCount + dropped,
			Time:                  ev.Time,
		}
	}
	return out
}

func (s allowlistSpan) Links() []sdktrace.Link {
	orig := s.ReadOnlySpan.Links()
	if len(orig) == 0 {
		return nil
	}
	out := make([]sdktrace.Link, len(orig))
	for i, lnk := range orig {
		kept, dropped := filterAllowlistedAttrs(lnk.Attributes, s.policy)
		out[i] = sdktrace.Link{
			SpanContext:           lnk.SpanContext,
			Attributes:            kept,
			DroppedAttributeCount: lnk.DroppedAttributeCount + dropped,
		}
	}
	return out
}

func (e *allowlistExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	if e == nil || e.next == nil || len(spans) == 0 {
		return nil
	}
	filtered := make([]sdktrace.ReadOnlySpan, len(spans))
	for i, sp := range spans {
		filtered[i] = allowlistSpan{ReadOnlySpan: sp, policy: e.policy}
	}
	return e.next.ExportSpans(ctx, filtered)
}

func (e *allowlistExporter) Shutdown(ctx context.Context) error {
	if e == nil || e.next == nil {
		return nil
	}
	return e.next.Shutdown(ctx)
}

func buildOTLPHTTPOptions(resolvedURL string) ([]otlptracehttp.Option, []otlpmetrichttp.Option, error) {
	u, err := url.Parse(resolvedURL)
	if err != nil || u.Host == "" {
		return nil, nil, fmt.Errorf("telemetry: parse resolved otlp url %q: %w", resolvedURL, err)
	}

	traceOpts := []otlptracehttp.Option{otlptracehttp.WithEndpoint(u.Host)}
	metricOpts := []otlpmetrichttp.Option{otlpmetrichttp.WithEndpoint(u.Host)}

	if u.Scheme == schemeHTTP {
		traceOpts = append(traceOpts, otlptracehttp.WithInsecure())
		metricOpts = append(metricOpts, otlpmetrichttp.WithInsecure())
	}
	if trimmedPath := strings.TrimRight(u.Path, "/"); trimmedPath != "" {
		traceOpts = append(traceOpts, otlptracehttp.WithURLPath(trimmedPath+otlpTracesPath))
		metricOpts = append(metricOpts, otlpmetrichttp.WithURLPath(trimmedPath+otlpMetricsPath))
	}
	return traceOpts, metricOpts, nil
}
