package httpkit

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/i18n"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

// DefaultTenantHeader is the canonical HTTP request header selecting an explicit tenant scope.
const DefaultTenantHeader = "X-Memoh-Tenant-ID"

const (
	upgradeWebSocket = "websocket"

	httpkitInstrumentationName = "github.com/felinics/memoh/v2/server/kernel/httpkit"
	metricHTTPServerPanics     = "http.server.panics"
	metricUnitPanic            = "{panic}"
	attrPanicPlane             = "plane"
	attrPanicRoute             = "route"
	panicPlaneAnonymous        = "anonymous"
	panicPlaneInternal         = "internal"
	panicCallerSkip            = 2
	defaultInternalMessage     = "internal server error"
)

var _ routeMatcher = (*Router)(nil)

// RequestMeta captures sanitized edge client network and transport metadata for the active HTTP request.
type RequestMeta struct {
	// RequestID is the authoritative req_ TypeID request correlation identifier.
	RequestID string
	// UpstreamRequestID records a validated non-req_ request identifier from a trusted hop, when present.
	UpstreamRequestID string
	// ClientIP is the parsed remote peer IP address without port.
	ClientIP string
	// Host is the normalized lowercase request hostname without port, resolved from trusted forwarded hosts or the HTTP Host header.
	Host string
	// UserAgent is the bounded inbound User-Agent header value.
	UserAgent string
	// AcceptLanguage is the bounded inbound Accept-Language header value.
	AcceptLanguage string
	// LocalPlainHTTP reports whether the request arrived over loopback plain HTTP.
	LocalPlainHTTP bool
}

// EdgeConfig configures trusted browser origins, reverse proxy CIDRs, and request metadata policies.
type EdgeConfig struct {
	// TrustedOrigins lists exact "scheme://host[:port]" origins trusted for CSRF and CORS.
	TrustedOrigins []string `json:"trusted_origins,omitzero"`
	// TrustedProxyCIDRs lists reverse-proxy CIDR ranges allowed to supply X-Forwarded-For client IPs.
	TrustedProxyCIDRs []string `json:"trusted_proxy_cidrs,omitzero" doc:"Reverse-proxy CIDR ranges trusted to supply X-Forwarded-For client IP hops"`
	// TenantHeader overrides DefaultTenantHeader when selecting an explicit tenant scope.
	TenantHeader string `json:"tenant_header,omitzero"`
	// AllowLocalPlainHTTP explicitly opts local loopback plain-HTTP development requests into LocalPlainHTTP metadata
	// and non-Secure redirect cookie downgrade; forbidden outside development environments.
	AllowLocalPlainHTTP bool `json:"allow_local_plain_http,omitzero" doc:"Allow loopback plain HTTP to downgrade Secure cookies in local development only"`
	// AllowPrivateNetworkPlainHTTP opts loopback and RFC 1918 / ULA / link-local plain-HTTP requests into
	// LocalPlainHTTP metadata when operating in private_network transport mode (wired programmatically by bootstrap).
	AllowPrivateNetworkPlainHTTP bool `json:"-"`
	// LocaleMatcher negotiates Accept-Language headers onto context when configured.
	LocaleMatcher *i18n.Matcher `json:"-"`
}

type (
	requestMetaKey     struct{}
	ceremonyCookiesKey struct{}
	edgeStateKey       struct{}
)

type edgeState struct {
	mu           sync.Mutex
	span         trace.Span
	method       string
	route        string
	routeSet     bool
	defaultPlane string
}

type armedSessionActivity struct {
	fn     SessionActivityFunc
	ctx    context.Context
	logger *slog.Logger
}

type statusRecorder struct {
	http.ResponseWriter
	status        int
	wroteHeader   bool
	we            *telemetry.WideEvent
	sessionMu     sync.Mutex
	armedActivity *armedSessionActivity
}

type routeMatcher interface {
	HasRoute(r *http.Request) bool
}

type edgeRuntime struct {
	cfg            EdgeConfig
	router         *Router
	matcher        routeMatcher
	protected      http.Handler
	authn          Authenticator
	logger         *slog.Logger
	trustedOrigins map[string]struct{}
	trustedProxies []netip.Prefix
	localeMatcher  *i18n.Matcher
}

// DefaultEdgeConfig returns a zero-trust EdgeConfig with no cross-origin browser exemptions.
func DefaultEdgeConfig() EdgeConfig {
	return EdgeConfig{TenantHeader: DefaultTenantHeader}
}

// WithCeremonyCookies attaches only preselected, short-lived ceremony values.
func WithCeremonyCookies(ctx context.Context, values map[string]string) context.Context {
	return context.WithValue(ctx, ceremonyCookiesKey{}, values)
}

// CeremonyCookie reads a value selected by the matched redirect route.
func CeremonyCookie(ctx context.Context, name string) (string, bool) {
	values, _ := ctx.Value(ceremonyCookiesKey{}).(map[string]string)
	value, ok := values[name]
	return value, ok
}

// WithRequestMeta attaches RequestMeta onto ctx and projects client network metadata
// into authctx.ClientMeta for transport-agnostic downstream consumers, clearing any
// pre-existing ClientMeta when both ClientIP and UserAgent are empty.
func WithRequestMeta(ctx context.Context, meta RequestMeta) context.Context {
	ctx = withRequestMetaOnly(ctx, meta)
	if meta.ClientIP != "" || meta.UserAgent != "" {
		return authctx.WithClientMeta(ctx, authctx.ClientMeta{
			ClientIP:  meta.ClientIP,
			UserAgent: meta.UserAgent,
		})
	}
	if authctx.ClientMetaFromContext(ctx) != (authctx.ClientMeta{}) {
		return authctx.WithClientMeta(ctx, authctx.ClientMeta{})
	}
	return ctx
}

func withRequestMetaOnly(ctx context.Context, meta RequestMeta) context.Context {
	return context.WithValue(ctx, requestMetaKey{}, meta)
}

// RequestMetaFromContext extracts RequestMeta from ctx, returning a zero value if absent.
func RequestMetaFromContext(ctx context.Context) RequestMeta {
	if ctx == nil {
		return RequestMeta{}
	}
	meta, _ := ctx.Value(requestMetaKey{}).(RequestMeta)
	return meta
}

// RecordRoute stamps a matched low-cardinality route pattern (e.g. "/webhooks/provider" or "/memoh.iam.v1.TenantService/GetTenant")
// onto the otelhttp metric Labeler, the edge HTTP server Span, and the canonical request WideEvent.
func RecordRoute(ctx context.Context, method, routePattern string) {
	if ctx == nil || routePattern == "" {
		return
	}

	var span trace.Span
	resolvedMethod := strings.ToUpper(strings.TrimSpace(method))
	if st, ok := ctx.Value(edgeStateKey{}).(*edgeState); ok && st != nil {
		st.mu.Lock()
		if st.routeSet {
			st.mu.Unlock()
			return
		}
		st.routeSet = true
		st.route = routePattern
		span = st.span
		if resolvedMethod == "" {
			resolvedMethod = st.method
		}
		st.mu.Unlock()
	}
	if span == nil {
		span = trace.SpanFromContext(ctx)
	}

	if labeler, ok := otelhttp.LabelerFromContext(ctx); ok {
		labeler.Add(semconv.HTTPRoute(routePattern))
	}
	if span != nil {
		if resolvedMethod != "" {
			span.SetName(resolvedMethod + " " + routePattern)
		} else {
			span.SetName(routePattern)
		}
		if span.IsRecording() {
			span.SetAttributes(semconv.HTTPRoute(routePattern))
		}
	}
	if we := telemetry.WideEventFromContext(ctx); we != nil {
		we.Set("http_route", routePattern)
	}
}

// EdgeMiddleware enforces browser origin policy and authenticates before scrubbing raw credentials.
// Inbound traceparents are linked to independent server traces; unmatched requests use
// "HTTP <METHOD>" span names, and wide events record paths without query strings.
func EdgeMiddleware(
	next http.Handler,
	cfg EdgeConfig,
	authn Authenticator,
	logger *slog.Logger,
	otelOpts ...otelhttp.Option,
) http.Handler {
	csrf, trustedOrigins := buildEdgeCSRFProtection(next, cfg.TrustedOrigins)
	protected := csrf.Handler(next)
	router, _ := next.(*Router)
	matcher, _ := next.(routeMatcher)

	localeMatcher := cfg.LocaleMatcher
	if localeMatcher == nil {
		localeMatcher = i18n.DefaultMatcher()
	}

	rt := &edgeRuntime{
		cfg:            cfg,
		router:         router,
		matcher:        matcher,
		protected:      protected,
		authn:          authn,
		logger:         logger,
		trustedOrigins: trustedOrigins,
		trustedProxies: parseTrustedProxyCIDRs(cfg.TrustedProxyCIDRs),
		localeMatcher:  localeMatcher,
	}

	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveEdgeRequest(w, r, rt)
	})

	handlerOpts := make([]otelhttp.Option, 0, len(otelOpts)+3)
	handlerOpts = append(handlerOpts,
		otelhttp.WithPublicEndpointFn(func(*http.Request) bool { return true }),
		otelhttp.WithFilter(func(r *http.Request) bool {
			return !isProbeRequest(r) && !isWebSocketUpgrade(r)
		}),
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
			return "HTTP " + r.Method
		}),
	)
	handlerOpts = append(handlerOpts, otelOpts...)

	return otelhttp.NewHandler(inner, "http.edge", handlerOpts...)
}

// InternalEdgeMiddleware wraps the internal ConnectRPC H2C listener (:19090) with X-Request-Id propagation,
// RequestMeta attachment, and canonical WideEvent summary logging without creating a duplicate otelhttp server span
// or projecting internal peer network metadata into authctx.ClientMeta.
func InternalEdgeMiddleware(next http.Handler, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		probe := isProbeRequest(r)

		reqID, upstreamReqID := resolveInternalRequestID(r)
		w.Header().Set(HeaderRequestID, reqID)

		ctx, we := telemetry.NewWideEvent(r.Context())
		ctx = telemetry.WithRequestID(ctx, reqID)
		if probe {
			ctx = telemetry.SuppressTracing(ctx)
		}
		ctx = context.WithValue(ctx, edgeStateKey{}, &edgeState{
			method:       strings.ToUpper(strings.TrimSpace(r.Method)),
			defaultPlane: panicPlaneInternal,
		})
		ctx = withRequestMetaOnly(ctx, extractRequestMeta(r, reqID, upstreamReqID, nil, false))
		if authctx.ClientMetaFromContext(ctx) != (authctx.ClientMeta{}) {
			ctx = authctx.WithClientMeta(ctx, authctx.ClientMeta{})
		}

		we.Set("request_id", reqID)
		if upstreamReqID != "" {
			we.Set("upstream_request_id", upstreamReqID)
		}
		we.Set("plane", panicPlaneInternal)
		we.Set("method", r.Method)
		we.Set("path", r.URL.Path)

		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK, we: we}
		defer func() {
			if recovered := recover(); recovered != nil {
				handleEdgePanic(ctx, rec, r, nil, we, logger, probe, start, recovered, "rpc.server", "internal_rpc_request")
			}
		}()

		next.ServeHTTP(rec, r.WithContext(ctx))
		if !probe || rec.status >= http.StatusBadRequest {
			we.Emit(ctx, logger, "internal_rpc_request", rec.status, time.Since(start))
		}
	})
}

// RecordPanicTelemetry records panic counter metrics, OpenTelemetry span exception attributes,
// WideEvent failure status, and error-tracking capture once per request.
func RecordPanicTelemetry(ctx context.Context, op, route, method string, recovered any, pcs []uintptr) {
	if IsAbortHandlerPanic(recovered) {
		return
	}
	we := telemetry.WideEventFromContext(ctx)
	if we != nil {
		we.SetError(apperr.CodeInternalError, apperr.KindInternal.String(), http.StatusInternalServerError)
		if !we.TryMarkErrorRecorded() {
			return
		}
	}

	resolvedRoute := route
	if resolvedRoute == "" {
		resolvedRoute = routeFromContext(ctx)
	}
	resolvedMethod := method
	if resolvedMethod == "" {
		resolvedMethod = methodFromContext(ctx)
	}

	recordServerPanicMetric(ctx, resolvedRoute)
	recordPanicSpan(ctx, recovered, pcs)

	telemetry.CapturePanic(ctx, telemetry.PanicReport{
		Panic:     recovered,
		PCs:       pcs,
		Op:        op,
		Route:     resolvedRoute,
		Method:    resolvedMethod,
		RequestID: RequestMetaFromContext(ctx).RequestID,
	})
}

// IsAbortHandlerPanic reports whether recovered is net/http's ErrAbortHandler sentinel.
func IsAbortHandlerPanic(recovered any) bool {
	err, ok := recovered.(error)
	return ok && errors.Is(err, http.ErrAbortHandler)
}

func serveEdgeRequest(w http.ResponseWriter, r *http.Request, rt *edgeRuntime) {
	start := time.Now()
	probe := isProbeRequest(r)

	ctx, we := telemetry.NewWideEvent(r.Context())
	rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK, we: we}
	ctx = initEdgeContext(ctx, rec, r, we, probe, rt.trustedProxies, rt.cfg.AllowLocalPlainHTTP, rt.cfg.AllowPrivateNetworkPlainHTTP, rt.localeMatcher)
	r = r.WithContext(ctx)

	defer func() {
		if recovered := recover(); recovered != nil {
			handleEdgePanic(ctx, rec, r, rt.router, we, rt.logger, probe, start, recovered, "http.server", "http_request")
		}
	}()

	if (rt.router == nil || !rt.router.isPublicCacheable(r)) && applyCORSAndHandlePreflight(rec, r, rt.cfg, rt.trustedOrigins) {
		scrubCredentialHeaders(r)
		rec.WriteHeader(http.StatusNoContent)
		if !probe {
			we.Emit(ctx, rt.logger, "http_request", http.StatusNoContent, time.Since(start))
		}
		return
	}

	if rt.matcher == nil || rt.matcher.HasRoute(r) {
		var handled bool
		ctx, handled = authenticateEdgeRequest(ctx, rec, r, rt.router, rt.authn, we, rt.logger, probe, start)
		if handled {
			return
		}
		defer clearEdgeSessionActivity(ctx, rec)
		if rt.router != nil {
			ctx = rt.router.captureCeremonyCookies(ctx, r)
		}
	}
	// Downstream handlers and logs must never receive raw credentials.
	scrubCredentialHeaders(r)

	rt.protected.ServeHTTP(rec, r.WithContext(ctx))
	if !rec.wroteHeader {
		rec.commitSessionActivity(rec.status)
	}
	if !probe || rec.status >= http.StatusBadRequest {
		we.Emit(ctx, rt.logger, "http_request", rec.status, time.Since(start))
	}
}

func handleEdgePanic(
	ctx context.Context,
	rec *statusRecorder,
	r *http.Request,
	router *Router,
	we *telemetry.WideEvent,
	logger *slog.Logger,
	probe bool,
	start time.Time,
	recovered any,
	op, logMsg string,
) {
	if IsAbortHandlerPanic(recovered) {
		panic(recovered)
	}
	pcs := telemetry.CaptureCallers(panicCallerSkip)
	scrubCredentialHeaders(r)

	var route, method string
	if r != nil {
		method = r.Method
		if r.URL != nil {
			route = routeFromContext(ctx)
			if route == "" {
				route = r.URL.Path
			}
		}
	}
	RecordPanicTelemetry(ctx, op, route, method, recovered, pcs)

	if rec != nil && !rec.wroteHeader {
		err := apperr.New(apperr.KindInternal, apperr.CodeInternalError, defaultInternalMessage)
		if isConnectEdgeRequest(router, r) {
			WriteConnectError(ctx, rec, r, err, http.StatusInternalServerError)
		} else {
			WriteError(ctx, rec, err)
		}
	}
	status := http.StatusInternalServerError
	if rec != nil && rec.wroteHeader && rec.status != 0 {
		status = rec.status
	}
	if !probe || status >= http.StatusBadRequest {
		we.Emit(ctx, logger, logMsg, status, time.Since(start))
	}
}

func recordServerPanicMetric(ctx context.Context, route string) {
	plane := panicPlaneAnonymous
	if ac, ok := authctx.FromContext(ctx); ok && ac.Plane != "" {
		plane = string(ac.Plane)
	} else if st, ok := ctx.Value(edgeStateKey{}).(*edgeState); ok && st != nil && st.defaultPlane != "" {
		plane = st.defaultPlane
	}
	counter, err := otel.GetMeterProvider().Meter(httpkitInstrumentationName).Int64Counter(
		metricHTTPServerPanics,
		metric.WithUnit(metricUnitPanic),
		metric.WithDescription("Count of recovered panics across HTTP and ConnectRPC server handlers."),
	)
	if err != nil {
		return
	}
	counter.Add(ctx, 1, metric.WithAttributes(
		attribute.String(attrPanicPlane, plane),
		attribute.String(attrPanicRoute, route),
	))
}

func recordPanicSpan(ctx context.Context, recovered any, pcs []uintptr) {
	span := trace.SpanFromContext(ctx)
	if !span.IsRecording() {
		return
	}
	var panicErr error
	if err, ok := recovered.(error); ok {
		panicErr = err
	} else {
		panicErr = fmt.Errorf("panic: %v", recovered)
	}
	var recOpts []trace.EventOption
	if stack := apperr.FormatStackFrames(pcs); stack != "" {
		recOpts = append(recOpts, trace.WithAttributes(semconv.ExceptionStacktrace(stack)))
	}
	span.RecordError(panicErr, recOpts...)
	span.SetStatus(codes.Error, apperr.CodeInternalError)
}

func routeFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	st, ok := ctx.Value(edgeStateKey{}).(*edgeState)
	if !ok || st == nil {
		return ""
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.route
}

func methodFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	st, ok := ctx.Value(edgeStateKey{}).(*edgeState)
	if !ok || st == nil {
		return ""
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.method
}

func initEdgeContext(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	we *telemetry.WideEvent,
	probe bool,
	trustedProxies []netip.Prefix,
	allowLocalPlainHTTP bool,
	allowPrivateNetworkPlainHTTP bool,
	localeMatcher *i18n.Matcher,
) context.Context {
	reqID, upstreamReqID := resolveEdgeRequestID(r, trustedProxies)
	w.Header().Set(HeaderRequestID, reqID)
	ctx = telemetry.WithRequestID(ctx, reqID)

	if probe {
		// Suppress downstream child spans (e.g. /readyz DB & Redis pings) at the OTel Sampler layer.
		ctx = telemetry.SuppressTracing(ctx)
	}
	rootSpan := trace.SpanFromContext(ctx)
	we.SetRootSpan(rootSpan)
	if rootSpan.IsRecording() {
		spanAttrs := []attribute.KeyValue{attribute.String(telemetry.AttrRequestID, reqID)}
		if upstreamReqID != "" {
			spanAttrs = append(spanAttrs, attribute.String(telemetry.AttrUpstreamRequestID, upstreamReqID))
		}
		rootSpan.SetAttributes(spanAttrs...)
	}
	ctx = context.WithValue(ctx, edgeStateKey{}, &edgeState{
		span:   rootSpan,
		method: strings.ToUpper(strings.TrimSpace(r.Method)),
	})
	meta := extractRequestMetaWithPolicy(r, reqID, upstreamReqID, trustedProxies, allowLocalPlainHTTP, allowPrivateNetworkPlainHTTP)
	ctx = WithRequestMeta(ctx, meta)
	if loc, ok := localeMatcher.MatchAcceptLanguage(meta.AcceptLanguage); ok {
		ctx = i18n.WithLocale(ctx, loc)
	}

	we.Set("request_id", reqID)
	if upstreamReqID != "" {
		we.Set("upstream_request_id", upstreamReqID)
	}
	we.Set("method", r.Method)
	we.Set("path", r.URL.Path)

	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		traceID := sc.TraceID().String()
		w.Header().Set(HeaderTraceID, traceID)
		we.Set("trace_id", traceID)
		we.Set("span_id", sc.SpanID().String())
	}
	return ctx
}

func recordedHTTPStatus(w http.ResponseWriter) int {
	if rec, ok := w.(*statusRecorder); ok && rec.wroteHeader {
		return rec.status
	}
	return http.StatusInternalServerError
}

func isProbeRequest(r *http.Request) bool {
	if r == nil || r.URL == nil {
		return false
	}
	switch r.URL.Path {
	case HealthzPath, ReadyzPath, LivezPath:
		return true
	default:
		return false
	}
}

func isWebSocketUpgrade(r *http.Request) bool {
	return r != nil && strings.EqualFold(strings.TrimSpace(r.Header.Get(HeaderUpgrade)), upgradeWebSocket)
}

func isConnectEdgeRequest(router *Router, r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.Header.Get(HeaderConnectProtocolVersion) != "" ||
		strings.HasPrefix(strings.ToLower(strings.TrimSpace(r.Header.Get(HeaderContentType))), MediaTypeConnectPrefix) {
		return true
	}
	return router != nil && router.IsConnectPath(r.URL.Path)
}

func (s *statusRecorder) WriteHeader(code int) {
	if code >= http.StatusContinue && code < http.StatusOK && code != http.StatusSwitchingProtocols {
		s.ResponseWriter.WriteHeader(code)
		return
	}
	if !s.wroteHeader {
		s.status = code
		s.wroteHeader = true
		s.commitSessionActivity(code)
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(p []byte) (int, error) {
	if !s.wroteHeader {
		s.WriteHeader(http.StatusOK)
	}
	return s.ResponseWriter.Write(p)
}

func (s *statusRecorder) Flush() {
	if !s.wroteHeader {
		s.WriteHeader(http.StatusOK)
	}
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	s.clearArmedSessionActivity()
	conn, rw, err := http.NewResponseController(s.ResponseWriter).Hijack()
	if err == nil && !s.wroteHeader {
		s.status = http.StatusSwitchingProtocols
		s.wroteHeader = true
	}
	return conn, rw, err
}

func (s *statusRecorder) Unwrap() http.ResponseWriter {
	return s.ResponseWriter
}

func (s *statusRecorder) wideEvent() *telemetry.WideEvent {
	return s.we
}

func (s *statusRecorder) armSessionActivity(ctx context.Context, fn SessionActivityFunc, logger *slog.Logger) {
	if fn == nil {
		return
	}
	s.sessionMu.Lock()
	s.armedActivity = &armedSessionActivity{
		fn:     fn,
		ctx:    ctx,
		logger: logger,
	}
	s.sessionMu.Unlock()
}

func (s *statusRecorder) takeArmedSessionActivity() *armedSessionActivity {
	s.sessionMu.Lock()
	armed := s.armedActivity
	s.armedActivity = nil
	s.sessionMu.Unlock()
	return armed
}

func (s *statusRecorder) clearArmedSessionActivity() {
	s.takeArmedSessionActivity()
}

func (s *statusRecorder) commitSessionActivity(code int) {
	armed := s.takeArmedSessionActivity()
	if armed == nil || armed.fn == nil {
		return
	}
	if !shouldFlushSessionCookies(code) {
		return
	}
	h := s.Header()
	if hasCacheControlToken(h.Values(HeaderCacheControl), cacheControlPublicToken) {
		return
	}
	outcome, err := armed.fn(armed.ctx)
	if err != nil {
		if armed.logger != nil {
			armed.logger.WarnContext(armed.ctx, "session_activity_record_failed", slog.String("error", err.Error()))
		}
		return
	}
	if outcome.Renewed {
		we := s.we
		if we == nil {
			we = telemetry.WideEventFromContext(armed.ctx)
		}
		if we != nil {
			we.Set(wideFieldSessionRenewed, true)
		}
	}
	writeNonCollidingSessionCookies(s.ResponseWriter, h, outcome.Cookies)
}
