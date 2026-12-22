// Package httpkit provides hardened stdlib HTTP servers, OTel/CSRF/CORS edge middleware,
// immediate credential header scrubbing, and strongly-encapsulated non-RPC edge route primitives.
package httpkit

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

// Canonical HTTP headers, media types, cookie prefixes, probe paths, and edge error codes.
const (
	// HeaderContentType is the HTTP Content-Type header name.
	HeaderContentType = "Content-Type"
	// HeaderAuthorization is the HTTP Authorization header name.
	HeaderAuthorization = "Authorization"
	// HeaderAccept is the HTTP Accept header name.
	HeaderAccept = "Accept"
	// HeaderAcceptLanguage is the HTTP Accept-Language header name.
	HeaderAcceptLanguage = "Accept-Language"
	// HeaderUserAgent is the HTTP User-Agent header name.
	HeaderUserAgent = "User-Agent"
	// HeaderOrigin is the HTTP Origin header name.
	HeaderOrigin = "Origin"
	// HeaderCookie is the HTTP Cookie header name.
	HeaderCookie = "Cookie"
	// HeaderSetCookie is the HTTP Set-Cookie header name.
	HeaderSetCookie = "Set-Cookie"
	// HeaderLocation is the HTTP Location header name.
	HeaderLocation = "Location"
	// HeaderAllow is the HTTP Allow header name.
	HeaderAllow = "Allow"
	// HeaderVary is the HTTP Vary header name.
	HeaderVary = "Vary"
	// HeaderUpgrade is the HTTP Upgrade header name.
	HeaderUpgrade = "Upgrade"
	// HeaderCacheControl is the HTTP Cache-Control header name.
	HeaderCacheControl = "Cache-Control"
	// HeaderReferrerPolicy is the HTTP Referrer-Policy header name.
	HeaderReferrerPolicy = "Referrer-Policy"
	// HeaderRetryAfter is the HTTP Retry-After header name.
	HeaderRetryAfter = "Retry-After"
	// HeaderRequestID is the canonical request correlation header name.
	HeaderRequestID = "X-Request-ID"
	// HeaderTraceID is the canonical trace correlation response header name.
	HeaderTraceID = "X-Trace-Id"
	// HeaderForwardedFor is the reverse-proxy client IP chain header name.
	HeaderForwardedFor = "X-Forwarded-For"
	// HeaderForwardedProto is the reverse-proxy forwarded scheme header name.
	HeaderForwardedProto = "X-Forwarded-Proto"
	// HeaderForwardedHost is the reverse-proxy forwarded host header name.
	HeaderForwardedHost = "X-Forwarded-Host"
	// HeaderConnectProtocolVersion is the ConnectRPC protocol version header name.
	HeaderConnectProtocolVersion = "Connect-Protocol-Version"
	// HeaderActOnBehalfOf is the optional HTTP request header carrying requester attribution for delegated staff machine calls.
	HeaderActOnBehalfOf = "X-Memoh-Act-On-Behalf-Of"
	// HeaderCaptchaProvider is the HTTP request header identifying the captcha provider used to mint the challenge token.
	HeaderCaptchaProvider = "X-Memoh-Captcha-Provider"
	// HeaderCaptchaToken is the HTTP request header carrying the single-use captcha verification token.
	HeaderCaptchaToken = "X-Memoh-Captcha-Token" //nolint:gosec // G101: HTTP header name constant, not credential material.
	// HeaderSessionActivity is the optional HTTP request header allowing clients to mark passive background requests.
	HeaderSessionActivity = "X-Memoh-Session-Activity"
	// SessionActivityPassive is the HeaderSessionActivity value that opts a request out of sliding session renewal.
	SessionActivityPassive = "passive"

	// CacheControlNoStore disables HTTP caching on sensitive endpoints.
	CacheControlNoStore = "no-store"
	// ReferrerPolicyNoReferrer strips Referer headers on redirect responses.
	ReferrerPolicyNoReferrer = "no-referrer"
	// AuthSchemeBearer is the Bearer HTTP authentication scheme token.
	AuthSchemeBearer = "Bearer"
	// AuthSchemeBearerPrefix is the Bearer authorization header prefix including trailing space.
	AuthSchemeBearerPrefix = "Bearer "

	// MediaTypeJSON is the unparameterized JSON media type.
	MediaTypeJSON = "application/json"
	// MediaTypeJSONUTF8 is the UTF-8 JSON Content-Type header value.
	MediaTypeJSONUTF8 = "application/json; charset=utf-8"
	// MediaTypeProblemJSON is the RFC 9457 Problem Details Content-Type header value.
	MediaTypeProblemJSON = "application/problem+json"
	// MediaTypeConnectPrefix is the streaming ConnectRPC Content-Type prefix.
	MediaTypeConnectPrefix = "application/connect+"
	// MediaTypeFormURLEncoded is the HTML form POST media type.
	MediaTypeFormURLEncoded = "application/x-www-form-urlencoded"

	// HostCookiePrefix is the __Host- cookie prefix enforcing Secure, Path=/, and no Domain attribute.
	HostCookiePrefix = "__Host-"
	// SecureCookiePrefix is the __Secure- cookie prefix enforcing the Secure flag.
	SecureCookiePrefix = "__Secure-"

	// HealthzPath is the liveness probe HTTP path.
	HealthzPath = "/healthz"
	// ReadyzPath is the readiness probe HTTP path.
	ReadyzPath = "/readyz"
	// LivezPath is the Kubernetes liveness probe HTTP path.
	LivezPath = "/livez"

	// CodeRouteNotFound is returned when no registered route matches the HTTP path.
	CodeRouteNotFound = "http.route_not_found"
	// CodeMethodNotAllowed is returned when the path matches but the HTTP method does not.
	CodeMethodNotAllowed = "http.method_not_allowed"
	// CodeCSRFRejected is returned when cross-origin protection denies a request.
	CodeCSRFRejected = "http.csrf_rejected"
	// CodeUnsafeRedirect is returned when a redirect target fails open-redirect validation.
	CodeUnsafeRedirect = "http.unsafe_redirect"
	// CodeInvalidRedirectStatus is returned when a redirect handler emits a non-3xx status.
	CodeInvalidRedirectStatus = "http.invalid_redirect_status"
	// CodeInvalidActOnBehalfOfHeader is returned when X-Memoh-Act-On-Behalf-Of is duplicated, overlong, or contains control characters.
	CodeInvalidActOnBehalfOfHeader = "http.invalid_act_on_behalf_of_header"

	// SchemeHTTP is the plaintext HTTP URL scheme.
	SchemeHTTP = "http"
	// SchemeHTTPS is the TLS-protected HTTPS URL scheme.
	SchemeHTTPS = "https"

	readinessProbeTimeout = 2 * time.Second
	probeStatusOK         = "ok"
	probeStatusReady      = "ready"
	probeStatusNotReady   = "not_ready"
	probeReasonDraining   = "draining"
)

// RouteMeta records the permission and identity declared at route registration.
type RouteMeta struct {
	// OperationID uniquely identifies the registered edge operation.
	OperationID string
	// Method is the HTTP method matched by the route.
	Method string
	// Path is the URL path pattern matched by the route.
	Path string
	// Permission is the required authctx.Permission enforced before handler execution.
	Permission authctx.Permission
}

// ReadinessCheck defines a named dependency probe evaluated by GET /readyz under a bounded 2s deadline.
type ReadinessCheck struct {
	// Name identifies the dependency in /readyz failure diagnostics.
	Name string
	// Check verifies dependency health and returns a non-nil error when unready.
	Check func(ctx context.Context) error
}

// Router wraps a stdlib *http.ServeMux, atomic drain state, and route metadata tracking for ConnectRPC and edge HTTP primitives.
type Router struct {
	mu                sync.RWMutex
	mux               *http.ServeMux
	routes            []RouteMeta
	connectPrefixes   []string
	connectProcedures map[string]map[string]struct{}
	crossSitePosts    []string
	ceremonyCookies   map[string][]string
	skipCookieAuth    map[string]struct{}
	publicCacheable   map[string]struct{}
	draining          atomic.Bool
}

type muxMissRecorder struct {
	header http.Header
	status int
	body   []byte
}

// NewRouter starts with no routes or probes registered.
func NewRouter() *Router {
	return &Router{
		mux: http.NewServeMux(),
	}
}

// ServeHTTP dispatches incoming requests through the underlying ServeMux and maps unhandled misses to RFC 9457 error responses.
func (rt *Router) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, pattern := rt.mux.Handler(r)
	if pattern != "" {
		rt.mux.ServeHTTP(w, r)
		return
	}
	h, _ := rt.mux.Handler(r)
	rec := &muxMissRecorder{header: make(http.Header)}
	h.ServeHTTP(rec, r)
	switch rec.status {
	case http.StatusNotFound:
		rt.writeMuxError(w, r, apperr.New(apperr.KindNotFound, CodeRouteNotFound, "route not found"), http.StatusNotFound)
	case http.StatusMethodNotAllowed:
		if allow := rec.header.Get(HeaderAllow); allow != "" {
			w.Header().Set(HeaderAllow, allow)
		}
		rt.writeMuxError(
			w,
			r,
			apperr.FieldError(CodeMethodNotAllowed, "method not allowed", "http.method", apperr.ViolationNotAllowed, "HTTP method is not allowed"),
			http.StatusMethodNotAllowed,
		)
	default:
		rec.flushTo(w)
	}
}

// HasRoute reports whether r matches a registered HTTP route or ConnectRPC procedure on rt.
func (rt *Router) HasRoute(r *http.Request) bool {
	if rt == nil || r == nil || rt.mux == nil {
		return false
	}
	_, pattern := rt.mux.Handler(r)
	if pattern == "" || pattern == "/" {
		return false
	}
	rt.mu.RLock()
	allowed, isConnect := rt.connectProcedures[pattern]
	rt.mu.RUnlock()
	if isConnect && len(allowed) > 0 {
		_, ok := allowed[r.URL.Path]
		return ok
	}
	return true
}

// IsConnectPath reports whether path falls under a mounted ConnectRPC service prefix.
func (rt *Router) IsConnectPath(path string) bool {
	if rt == nil {
		return false
	}
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	for _, prefix := range rt.connectPrefixes {
		trimmed := strings.TrimRight(prefix, "/")
		if path == trimmed || strings.HasPrefix(path, trimmed+"/") {
			return true
		}
	}
	return false
}

// Routes returns a snapshot of all registered non-RPC RouteMeta entries for offline contract tests.
func (rt *Router) Routes() []RouteMeta {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return slices.Clone(rt.routes)
}

// ConnectPrefixes returns a snapshot of all mounted ConnectRPC service prefixes.
func (rt *Router) ConnectPrefixes() []string {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return slices.Clone(rt.connectPrefixes)
}

// CrossSitePostPatterns returns the exact registered cross-site POST patterns.
func (rt *Router) CrossSitePostPatterns() []string {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return slices.Clone(rt.crossSitePosts)
}

// SetDraining makes readiness fail without interrupting serving or liveness.
func (rt *Router) SetDraining(draining bool) {
	rt.draining.Store(draining)
}

// Draining reports whether the router has entered graceful drain mode.
func (rt *Router) Draining() bool {
	return rt.draining.Load()
}

// MountConnectProcedures mounts a ConnectRPC service handler along with its exact descriptor-derived
// procedure allowlist so only registered RPC methods populate http.route and span names.
func (rt *Router) MountConnectProcedures(prefix string, procedures []string, handler http.Handler) {
	trimmed := validateConnectMount(prefix, handler)

	allowed := make(map[string]struct{}, len(procedures))
	for _, proc := range procedures {
		if p := strings.TrimSpace(proc); p != "" {
			allowed[p] = struct{}{}
		}
	}

	rt.mu.Lock()
	rt.connectPrefixes = append(rt.connectPrefixes, trimmed)
	if rt.connectProcedures == nil {
		rt.connectProcedures = make(map[string]map[string]struct{})
	}
	rt.connectProcedures[trimmed] = allowed
	rt.mu.Unlock()

	rt.mux.Handle(trimmed, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := allowed[r.URL.Path]; ok {
			RecordRoute(r.Context(), r.Method, r.URL.Path)
		}
		handler.ServeHTTP(w, r)
	}))
}

// RegisterProbes mounts GET /healthz & GET /livez (pure process liveness) and GET /readyz (atomic drain + bounded 2s dependency checks).
func (rt *Router) RegisterProbes(readyChecks ...ReadinessCheck) {
	checks := slices.Clone(readyChecks)

	liveness := func(route string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			ctx := telemetry.SuppressTracing(r.Context())
			RecordRoute(ctx, r.Method, route)
			WriteJSON(w, http.StatusOK, statusResponse{Status: probeStatusOK})
		}
	}
	rt.mux.HandleFunc(http.MethodGet+" "+HealthzPath, liveness(HealthzPath))
	rt.mux.HandleFunc(http.MethodGet+" "+LivezPath, liveness(LivezPath))

	rt.mux.HandleFunc(http.MethodGet+" "+ReadyzPath, func(w http.ResponseWriter, r *http.Request) {
		ctx := telemetry.SuppressTracing(r.Context())
		RecordRoute(ctx, r.Method, ReadyzPath)
		if rt.Draining() {
			WriteJSON(w, http.StatusServiceUnavailable, statusResponse{Failed: []string{probeReasonDraining}, Status: probeStatusNotReady})
			return
		}

		failed := runReadinessChecks(ctx, checks)
		if len(failed) > 0 {
			WriteJSON(w, http.StatusServiceUnavailable, statusResponse{Failed: failed, Status: probeStatusNotReady})
			return
		}
		WriteJSON(w, http.StatusOK, statusResponse{Status: probeStatusReady})
	})
}

func (rt *Router) writeMuxError(w http.ResponseWriter, r *http.Request, err error, status int) {
	if isConnectEdgeRequest(rt, r) {
		WriteConnectError(r.Context(), w, r, err, status)
		return
	}
	writeErrorWithStatus(r.Context(), w, err, status)
}

func (rt *Router) captureCeremonyCookies(ctx context.Context, r *http.Request) context.Context {
	if r.Header.Get(HeaderCookie) == "" {
		return ctx
	}
	_, pattern := rt.mux.Handler(r)
	rt.mu.RLock()
	names := rt.ceremonyCookies[pattern]
	if len(names) == 0 && r.URL != nil {
		names = rt.ceremonyCookies[r.Method+" "+r.URL.Path]
	}
	rt.mu.RUnlock()
	if len(names) == 0 {
		return ctx
	}
	existing, _ := ctx.Value(ceremonyCookiesKey{}).(map[string]string)
	values := make(map[string]string, len(existing)+len(names))
	maps.Copy(values, existing)
	for _, name := range names {
		// Ambiguous duplicates must not bind a ceremony.
		if cookies := r.CookiesNamed(name); len(cookies) == 1 {
			values[name] = cookies[0].Value
		}
	}
	return WithCeremonyCookies(ctx, values)
}

func (rt *Router) shouldSkipCookieAuth(r *http.Request) bool {
	if rt == nil || r == nil || rt.mux == nil {
		return false
	}
	_, pattern := rt.mux.Handler(r)
	if pattern == "" {
		return false
	}
	rt.mu.RLock()
	_, ok := rt.skipCookieAuth[pattern]
	rt.mu.RUnlock()
	return ok
}

func (rt *Router) isPublicCacheable(r *http.Request) bool {
	if rt == nil || r == nil || rt.mux == nil {
		return false
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	_, pattern := rt.mux.Handler(r)
	if pattern == "" {
		return false
	}
	rt.mu.RLock()
	_, ok := rt.publicCacheable[pattern]
	rt.mu.RUnlock()
	return ok
}

func (rt *Router) recordRoute(meta RouteMeta) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.routes = append(rt.routes, meta)
}

func (m *muxMissRecorder) Header() http.Header { return m.header }

func (m *muxMissRecorder) WriteHeader(code int) {
	if m.status == 0 {
		m.status = code
	}
}

func (m *muxMissRecorder) Write(p []byte) (int, error) {
	if m.status == 0 {
		m.status = http.StatusOK
	}
	m.body = append(m.body, p...)
	return len(p), nil
}

func (m *muxMissRecorder) flushTo(w http.ResponseWriter) {
	for k, vals := range m.header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	if m.status == 0 {
		m.status = http.StatusOK
	}
	w.WriteHeader(m.status)
	if len(m.body) > 0 {
		_, _ = w.Write(m.body)
	}
}

func validateConnectMount(prefix string, handler http.Handler) string {
	trimmed := strings.TrimSpace(prefix)
	if trimmed == "" || !strings.HasPrefix(trimmed, "/") {
		panic(fmt.Sprintf("httpkit: MountConnectProcedures requires a leading-slash prefix, got %q", prefix))
	}
	if handler == nil {
		panic("httpkit: MountConnectProcedures requires a non-nil http.Handler")
	}
	return trimmed
}

func runReadinessChecks(ctx context.Context, checks []ReadinessCheck) []string {
	if len(checks) == 0 {
		return nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, readinessProbeTimeout)
	defer cancel()

	var failed []string
	for i, rc := range checks {
		if rc.Check == nil {
			continue
		}
		name := strings.TrimSpace(rc.Name)
		if name == "" {
			name = fmt.Sprintf("check_%d", i)
		}
		if err := rc.Check(probeCtx); err != nil {
			failed = append(failed, name)
		}
	}
	return failed
}

func sanitizeIdentifier(raw string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(raw) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "op"
	}
	return out
}
