package httpkit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

const (
	// DefaultWebhookMaxBodyBytes caps inbound webhook payloads when no limit is specified.
	DefaultWebhookMaxBodyBytes int64 = 1 << 20

	codeWebhookBusy             = "webhook.busy"
	codeWebhookInvalidSignature = "webhook.invalid_signature"
	webhookBusyRetryAfter       = 5 * time.Second
	webhookStatusAccepted       = "accepted"
	maxRedirectStatus           = 399
	asciiControlMax             = 0x20
	asciiDEL                    = 0x7f
)

// WebhookSpec configures an inbound third-party webhook endpoint mounted via RegisterWebhook.
type WebhookSpec struct {
	// OperationID overrides the auto-generated operation identifier for telemetry.
	OperationID string
	// Provider identifies the upstream webhook sender (for example github or oidc).
	Provider string
	// Path is the leading-slash HTTP POST path where the webhook is mounted.
	Path string
	// MaxBodyBytes overrides DefaultWebhookMaxBodyBytes when positive.
	MaxBodyBytes int64
	// MaxInFlight limits concurrent in-flight webhook requests when positive.
	MaxInFlight int
	// RateLimitCheck optionally enforces inbound request rate limiting before reading the body or verifying signatures.
	RateLimitCheck func(ctx context.Context, r *http.Request) error
}

// SignatureVerifier cryptographically verifies an inbound webhook request against its exact raw body bytes.
type SignatureVerifier interface {
	// Verify validates r's signature over rawBody and returns an error on mismatch.
	Verify(r *http.Request, rawBody []byte) error
}

// SignatureVerifierFunc adapts a function to SignatureVerifier.
type SignatureVerifierFunc func(r *http.Request, rawBody []byte) error

// WebhookHandler processes a signature-verified webhook payload.
type WebhookHandler func(ctx context.Context, headers http.Header, rawBody []byte) error

// RedirectSpec configures a browser callback or POST-handoff redirect endpoint with open-redirect protection.
type RedirectSpec struct {
	// OperationID overrides the auto-generated operation identifier for telemetry.
	OperationID string
	// Method specifies the HTTP method (defaults to GET).
	Method string
	// Path is the leading-slash HTTP path where the redirect endpoint is mounted.
	Path string
	// AllowedRedirectOrigins lists external "scheme://host[:port]" origins permitted for absolute redirects.
	AllowedRedirectOrigins []string
	// AllowCrossSitePost exempts this exact POST route from the edge origin check.
	AllowCrossSitePost bool
	// CeremonyCookies names short-lived proof cookies, never authentication cookies.
	CeremonyCookies []string
	// MaxBodyBytes caps inbound request body reads via http.MaxBytesReader when positive.
	MaxBodyBytes int64
}

// RedirectResult describes the validated redirect target, HTTP status code, and cookies to set.
// If the handler returns an error, only deletion cookies are written.
type RedirectResult struct {
	// Location is the validated relative path or allowed external URL redirect target.
	Location string
	// Status overrides the 3xx redirect status code (defaults to 303 on POST and 302 otherwise).
	Status int
	// Cookies lists hardened cookies to write alongside the redirect response.
	Cookies []*http.Cookie
}

// RedirectHandler executes browser redirect/handoff logic and returns a RedirectResult.
type RedirectHandler func(ctx context.Context, r *http.Request) (RedirectResult, error)

// RawRouteSpec configures a controlled native streaming or protocol HTTP endpoint.
type RawRouteSpec struct {
	// OperationID overrides the auto-generated operation identifier for telemetry.
	OperationID string
	// Method specifies the HTTP method for the raw endpoint.
	Method string
	// Path is the leading-slash HTTP path for the raw endpoint.
	Path string
	// SkipCookieAuth skips browser cookie session resolution on public immutable static asset routes
	// (valid only with authctx.Public; explicit Authorization: Bearer headers are still authenticated).
	SkipCookieAuth bool
	// PublicCacheable marks a public, cookie-less GET/HEAD static asset route as safe for shared CDN edge caching.
	// When true, EdgeMiddleware omits Vary: Origin and credentialed CORS headers on GET and HEAD requests.
	// Requires SkipCookieAuth, authctx.Public, and Method == http.MethodGet.
	PublicCacheable bool
	// SkipSessionRenewal opts an authenticated raw HTTP route out of post-authorization sliding session renewal.
	// Requires a non-public permission.
	SkipSessionRenewal bool
}

type (
	webhookReceiptKey struct{}
	webhookStateKey   struct{}
	webhookState      struct {
		pathValue func(string) string
		mu        sync.RWMutex
		verified  map[reflect.Type]any
	}
)

// WebhookReceiptTime is set before the router reads the request body.
func WebhookReceiptTime(ctx context.Context) time.Time {
	received, _ := ctx.Value(webhookReceiptKey{}).(time.Time)
	return received
}

// WebhookPathValue returns the matched route path parameter named name for an active
// RegisterWebhook request, or an empty string outside a webhook request context.
func WebhookPathValue(ctx context.Context, name string) string {
	if ctx == nil || name == "" {
		return ""
	}
	st, ok := ctx.Value(webhookStateKey{}).(*webhookState)
	if !ok || st == nil || st.pathValue == nil {
		return ""
	}
	return st.pathValue(name)
}

// SetWebhookVerified stores a type-keyed verified value on the active RegisterWebhook request context
// so SignatureVerifier implementations can pass verified domain state to WebhookHandler cleanly.
// It is a no-op when ctx is not associated with an active webhook request.
func SetWebhookVerified[T any](ctx context.Context, value T) {
	if ctx == nil {
		return
	}
	st, ok := ctx.Value(webhookStateKey{}).(*webhookState)
	if !ok || st == nil {
		return
	}
	key := reflect.TypeFor[T]()
	st.mu.Lock()
	if st.verified == nil {
		st.verified = make(map[reflect.Type]any)
	}
	st.verified[key] = value
	st.mu.Unlock()
}

// WebhookVerified retrieves a type-keyed verified value previously attached via SetWebhookVerified
// during the active RegisterWebhook request.
func WebhookVerified[T any](ctx context.Context) (T, bool) {
	var zero T
	if ctx == nil {
		return zero, false
	}
	st, ok := ctx.Value(webhookStateKey{}).(*webhookState)
	if !ok || st == nil {
		return zero, false
	}
	key := reflect.TypeFor[T]()
	st.mu.RLock()
	raw, exists := st.verified[key]
	st.mu.RUnlock()
	if !exists {
		return zero, false
	}
	if raw == nil {
		return zero, true
	}
	val, ok := raw.(T)
	if !ok {
		return zero, false
	}
	return val, true
}

// ParseOrigin validates and normalizes an HTTP or HTTPS origin ("scheme://host[:port]")
// without userinfo, non-root path, query, or fragment components.
func ParseOrigin(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("empty origin")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", err
	}
	if (u.Scheme != SchemeHTTP && u.Scheme != SchemeHTTPS) || u.Host == "" || u.Hostname() == "" || u.User != nil {
		return "", errors.New("origin must be http://host[:port] or https://host[:port]")
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", errors.New("origin must not include path, query, or fragment")
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host), nil
}

// Verify supplies fn with the exact body bytes received from the provider.
func (fn SignatureVerifierFunc) Verify(r *http.Request, rawBody []byte) error {
	return fn(r, rawBody)
}

// RegisterWebhook mounts a POST-only third-party webhook endpoint with mandatory cryptographic SignatureVerifier,
// bounded MaxBytesReader body reading (default 1 MiB), WideEvent & OTel Span provider attribution, and RFC 9457 error output.
func (rt *Router) RegisterWebhook(spec WebhookSpec, verifier SignatureVerifier, handler WebhookHandler) {
	provider, path, opID, maxBytes := validateWebhookSpec(spec, verifier, handler)

	rt.recordRoute(RouteMeta{
		OperationID: opID,
		Method:      http.MethodPost,
		Path:        path,
		Permission:  authctx.Public,
	})

	pattern := http.MethodPost + " " + path
	rt.recordRawRouteFlags(pattern, true, false)

	var inflight chan struct{}
	if spec.MaxInFlight > 0 {
		inflight = make(chan struct{}, spec.MaxInFlight)
	}
	rt.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), webhookReceiptKey{}, time.Now().UTC())
		ctx = context.WithValue(ctx, webhookStateKey{}, &webhookState{pathValue: r.PathValue})
		r = r.WithContext(ctx)
		RecordRoute(ctx, r.Method, path)
		scrubParameterizedPath(ctx, path)
		DiscardSessionActivity(ctx)
		if inflight != nil {
			select {
			case inflight <- struct{}{}:
				defer func() { <-inflight }()
			default:
				WriteError(ctx, w, apperr.New(apperr.KindRateLimited, codeWebhookBusy, "webhook receiver is at capacity").WithRetryAfter(webhookBusyRetryAfter))
				return
			}
		}
		if spec.RateLimitCheck != nil {
			if rlErr := spec.RateLimitCheck(ctx, r); rlErr != nil {
				WriteError(ctx, w, rlErr)
				return
			}
		}
		handleWebhookRequest(ctx, w, r, provider, maxBytes, verifier, handler)
	})
}

// RegisterRedirect mounts a browser OAuth/OIDC callback or POST-handoff redirect endpoint with compile-time mandatory
// authctx.Permission, hardened cookie defaults, and built-in open-redirect protection.
func (rt *Router) RegisterRedirect(spec RedirectSpec, perm authctx.Permission, handler RedirectHandler) {
	method, path, opID, allowedOrigins := validateRedirectSpec(spec, perm, handler)

	rt.recordRoute(RouteMeta{
		OperationID: opID,
		Method:      method,
		Path:        path,
		Permission:  perm,
	})

	pattern := method + " " + path
	rt.mu.Lock()
	if spec.AllowCrossSitePost && method == http.MethodPost {
		if strings.ContainsAny(path, "{}") || strings.HasSuffix(path, "/") {
			rt.mu.Unlock()
			panic("httpkit: cross-site POST bypass requires an exact path")
		}
		rt.crossSitePosts = append(rt.crossSitePosts, pattern)
	}
	if len(spec.CeremonyCookies) > 0 {
		if rt.ceremonyCookies == nil {
			rt.ceremonyCookies = make(map[string][]string)
		}
		rt.ceremonyCookies[pattern] = slices.Clone(spec.CeremonyCookies)
	}
	rt.mu.Unlock()

	maxBytes := spec.MaxBodyBytes
	rt.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		handleRedirectRequest(w, r, path, perm, allowedOrigins, maxBytes, handler)
	})
}

// RegisterCeremonyCookies registers short-lived ceremony proof cookie names (never session or
// authentication cookies) to be captured from an exact HTTP method and path before EdgeMiddleware
// scrubs raw Cookie headers. Wildcard segments and trailing-slash prefixes are rejected.
func (rt *Router) RegisterCeremonyCookies(method, path string, names ...string) {
	if rt == nil {
		panic("httpkit: RegisterCeremonyCookies requires a non-nil Router")
	}
	normMethod := strings.ToUpper(strings.TrimSpace(method))
	if normMethod == "" {
		panic("httpkit: RegisterCeremonyCookies requires a non-empty HTTP method")
	}
	normPath := strings.TrimSpace(path)
	if normPath == "" || !strings.HasPrefix(normPath, "/") || strings.ContainsAny(normPath, "{}") || strings.HasSuffix(normPath, "/") {
		panic(fmt.Sprintf("httpkit: RegisterCeremonyCookies requires an exact leading-slash path, got %q", path))
	}
	if len(names) == 0 {
		panic("httpkit: RegisterCeremonyCookies requires at least one cookie name")
	}
	cleanNames := make([]string, 0, len(names))
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" {
			panic("httpkit: RegisterCeremonyCookies requires non-empty cookie names")
		}
		if !slices.Contains(cleanNames, name) {
			cleanNames = append(cleanNames, name)
		}
	}
	pattern := normMethod + " " + normPath
	rt.mu.Lock()
	if rt.ceremonyCookies == nil {
		rt.ceremonyCookies = make(map[string][]string)
	}
	existing := rt.ceremonyCookies[pattern]
	for _, name := range cleanNames {
		if !slices.Contains(existing, name) {
			existing = append(existing, name)
		}
	}
	rt.ceremonyCookies[pattern] = existing
	rt.mu.Unlock()
}

// RegisterRawHTTP mounts a controlled native streaming or protocol HTTP endpoint with compile-time mandatory
// authctx.Permission, automatic Authorize enforcement, and route metadata tracking.
func (rt *Router) RegisterRawHTTP(spec RawRouteSpec, perm authctx.Permission, handler http.HandlerFunc) {
	method, path, opID := validateRawRouteSpec(spec, perm, handler)

	rt.recordRoute(RouteMeta{
		OperationID: opID,
		Method:      method,
		Path:        path,
		Permission:  perm,
	})

	pattern := method + " " + path
	rt.recordRawRouteFlags(pattern, spec.SkipCookieAuth, spec.PublicCacheable)

	rt.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		RecordRoute(ctx, r.Method, path)
		scrubParameterizedPath(ctx, path)
		if perm != authctx.Public {
			if err := authctx.Authorize(ctx, perm); err != nil {
				DiscardSessionActivity(ctx)
				WriteError(ctx, w, err)
				return
			}
			if spec.SkipSessionRenewal {
				DiscardSessionActivity(ctx)
			} else {
				ArmSessionActivity(ctx)
			}
		} else {
			DiscardSessionActivity(ctx)
		}
		handler(w, r)
	})
}

func validateRawRouteSpec(spec RawRouteSpec, perm authctx.Permission, handler http.HandlerFunc) (string, string, string) {
	if handler == nil {
		panic("httpkit: RegisterRawHTTP requires a non-nil http.HandlerFunc")
	}
	if strings.TrimSpace(string(perm)) == "" {
		panic("httpkit: RegisterRawHTTP requires a non-empty authctx.Permission")
	}
	method := strings.ToUpper(strings.TrimSpace(spec.Method))
	if method == "" {
		panic("httpkit: RegisterRawHTTP requires a non-empty HTTP method")
	}
	path := strings.TrimSpace(spec.Path)
	if path == "" || !strings.HasPrefix(path, "/") {
		panic(fmt.Sprintf("httpkit: RegisterRawHTTP requires a leading-slash path, got %q", spec.Path))
	}
	if spec.SkipCookieAuth && perm != authctx.Public {
		panic("httpkit: RegisterRawHTTP SkipCookieAuth requires authctx.Public")
	}
	if spec.PublicCacheable && (!spec.SkipCookieAuth || perm != authctx.Public || method != http.MethodGet) {
		panic("httpkit: RegisterRawHTTP PublicCacheable requires SkipCookieAuth, authctx.Public, and GET method")
	}
	if spec.SkipSessionRenewal && perm == authctx.Public {
		panic("httpkit: RegisterRawHTTP SkipSessionRenewal requires a non-public permission")
	}
	opID := strings.TrimSpace(spec.OperationID)
	if opID == "" {
		opID = "raw-" + sanitizeIdentifier(method+"-"+path)
	}
	return method, path, opID
}

func (rt *Router) recordRawRouteFlags(pattern string, skipCookieAuth, publicCacheable bool) {
	if !skipCookieAuth && !publicCacheable {
		return
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if skipCookieAuth {
		if rt.skipCookieAuth == nil {
			rt.skipCookieAuth = make(map[string]struct{})
		}
		rt.skipCookieAuth[pattern] = struct{}{}
	}
	if publicCacheable {
		if rt.publicCacheable == nil {
			rt.publicCacheable = make(map[string]struct{})
		}
		rt.publicCacheable[pattern] = struct{}{}
	}
}

func validateWebhookSpec(spec WebhookSpec, verifier SignatureVerifier, handler WebhookHandler) (string, string, string, int64) {
	if verifier == nil {
		panic("httpkit: RegisterWebhook requires a non-nil SignatureVerifier")
	}
	if handler == nil {
		panic("httpkit: RegisterWebhook requires a non-nil WebhookHandler")
	}
	provider := strings.TrimSpace(spec.Provider)
	if provider == "" {
		panic("httpkit: RegisterWebhook requires a non-empty WebhookSpec.Provider")
	}
	path := strings.TrimSpace(spec.Path)
	if path == "" || !strings.HasPrefix(path, "/") {
		panic(fmt.Sprintf("httpkit: RegisterWebhook requires a leading-slash path, got %q", spec.Path))
	}

	opID := strings.TrimSpace(spec.OperationID)
	if opID == "" {
		opID = "webhook-" + sanitizeIdentifier(provider)
	}
	maxBytes := spec.MaxBodyBytes
	if maxBytes <= 0 {
		maxBytes = DefaultWebhookMaxBodyBytes
	}
	return provider, path, opID, maxBytes
}

func handleWebhookRequest(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	provider string,
	maxBytes int64,
	verifier SignatureVerifier,
	handler WebhookHandler,
) {
	if we := telemetry.WideEventFromContext(ctx); we != nil {
		we.Set("webhook_provider", provider)
	}
	if span := trace.SpanFromContext(ctx); span.IsRecording() {
		span.SetAttributes(attribute.String(telemetry.AttrWebhookProvider, provider))
	}

	limitedBody := http.MaxBytesReader(w, r.Body, maxBytes)
	defer func() { _ = limitedBody.Close() }()

	rawBody, err := io.ReadAll(limitedBody)
	if err != nil {
		WriteError(ctx, w, err)
		return
	}
	if verifyErr := verifier.Verify(r, rawBody); verifyErr != nil {
		WriteError(ctx, w, wrapWebhookVerifyError(verifyErr))
		return
	}
	if err := handler(ctx, r.Header.Clone(), rawBody); err != nil {
		WriteError(ctx, w, err)
		return
	}
	WriteJSON(w, http.StatusOK, statusResponse{Status: webhookStatusAccepted})
}

func wrapWebhookVerifyError(err error) error {
	if ae, ok := errors.AsType[*apperr.Error](err); ok {
		switch ae.Kind {
		case apperr.KindInternal, apperr.KindDependency, apperr.KindRateLimited:
			return ae
		default:
		}
	}
	return apperr.Wrap(err, apperr.KindUnauthenticated, codeWebhookInvalidSignature, "invalid webhook signature")
}

func validateRedirectSpec(spec RedirectSpec, perm authctx.Permission, handler RedirectHandler) (string, string, string, map[string]struct{}) {
	if handler == nil {
		panic("httpkit: RegisterRedirect requires a non-nil RedirectHandler")
	}
	if strings.TrimSpace(string(perm)) == "" {
		panic("httpkit: RegisterRedirect requires a non-empty authctx.Permission")
	}
	path := strings.TrimSpace(spec.Path)
	if path == "" || !strings.HasPrefix(path, "/") {
		panic(fmt.Sprintf("httpkit: RegisterRedirect requires a leading-slash path, got %q", spec.Path))
	}
	method := strings.ToUpper(strings.TrimSpace(spec.Method))
	if method == "" {
		method = http.MethodGet
	}

	allowedOrigins := make(map[string]struct{}, len(spec.AllowedRedirectOrigins))
	for _, rawOrigin := range spec.AllowedRedirectOrigins {
		normalized, err := ParseOrigin(rawOrigin)
		if err != nil {
			panic(fmt.Sprintf("httpkit: invalid AllowedRedirectOrigins entry %q: %v", rawOrigin, err))
		}
		allowedOrigins[normalized] = struct{}{}
	}

	opID := strings.TrimSpace(spec.OperationID)
	if opID == "" {
		opID = "redirect-" + sanitizeIdentifier(method+"-"+path)
	}
	return method, path, opID, allowedOrigins
}

func scrubParameterizedPath(ctx context.Context, path string) {
	if !strings.Contains(path, "{") {
		return
	}
	if we := telemetry.WideEventFromContext(ctx); we != nil {
		we.Set("path", path)
	}
}

func handleRedirectRequest(
	w http.ResponseWriter,
	r *http.Request,
	path string,
	perm authctx.Permission,
	allowedOrigins map[string]struct{},
	maxBytes int64,
	handler RedirectHandler,
) {
	ctx := r.Context()
	RecordRoute(ctx, r.Method, path)
	scrubParameterizedPath(ctx, path)
	w.Header().Set(HeaderCacheControl, CacheControlNoStore)
	w.Header().Set(HeaderReferrerPolicy, ReferrerPolicyNoReferrer)
	if perm != authctx.Public {
		if err := authctx.Authorize(ctx, perm); err != nil {
			DiscardSessionActivity(ctx)
			WriteError(ctx, w, err)
			return
		}
	}
	DiscardSessionActivity(ctx)
	if maxBytes > 0 && r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	}

	res, err := handler(ctx, r)
	if err != nil {
		for _, cookie := range res.Cookies {
			if cookie != nil && cookie.MaxAge < 0 {
				writeRedirectCookie(w, r, cookie)
			}
		}
		WriteError(ctx, w, err)
		return
	}
	writeRedirectResponse(ctx, w, r, res, allowedOrigins)
}

func writeRedirectResponse(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	res RedirectResult,
	allowedOrigins map[string]struct{},
) {
	if !isAllowedRedirectLocation(res.Location, allowedOrigins) {
		WriteError(ctx, w, apperr.FieldError(CodeUnsafeRedirect, "redirect location is not allowed", "redirect_url", apperr.ViolationNotAllowed, "redirect location is not allowed"))
		return
	}

	status := res.Status
	if status == 0 {
		if r.Method == http.MethodPost {
			status = http.StatusSeeOther
		} else {
			status = http.StatusFound
		}
	}
	if status < http.StatusMultipleChoices || status > maxRedirectStatus {
		WriteError(ctx, w, apperr.FieldError(CodeInvalidRedirectStatus, "redirect status must be 3xx", "http.status", apperr.ViolationNotAllowed, "redirect status must be 3xx"))
		return
	}

	for _, cookie := range res.Cookies {
		if cookie != nil {
			writeRedirectCookie(w, r, cookie)
		}
	}
	w.Header().Set(HeaderLocation, res.Location)
	w.WriteHeader(status)
}

func writeRedirectCookie(w http.ResponseWriter, r *http.Request, cookie *http.Cookie) {
	ck := *cookie
	ck.HttpOnly = true
	localPlainHTTP := r != nil && RequestMetaFromContext(r.Context()).LocalPlainHTTP && isPlainHTTPPrivateOrLoopbackPeer(r)
	if ck.SameSite == http.SameSiteNoneMode || !localPlainHTTP || strings.HasPrefix(ck.Name, HostCookiePrefix) || strings.HasPrefix(ck.Name, SecureCookiePrefix) {
		ck.Secure = true
	}
	if ck.SameSite == 0 {
		ck.SameSite = http.SameSiteLaxMode
	}
	if ck.Path == "" {
		ck.Path = "/"
	}
	http.SetCookie(w, &ck)
}

func isAllowedRedirectLocation(loc string, allowedOrigins map[string]struct{}) bool {
	if loc == "" || hasControlChar(loc) {
		return false
	}
	if strings.HasPrefix(loc, "/") {
		return isAllowedRelativeRedirect(loc)
	}
	if strings.HasPrefix(loc, "\\") {
		return false
	}
	return isAllowedAbsoluteRedirect(loc, allowedOrigins)
}

func hasControlChar(s string) bool {
	for i := range len(s) {
		b := s[i]
		if b <= asciiControlMax || b == asciiDEL {
			return true
		}
	}
	return false
}

func isAllowedRelativeRedirect(loc string) bool {
	if len(loc) >= 2 && (loc[1] == '/' || loc[1] == '\\') {
		return false
	}
	pathPart := loc
	if idx := strings.IndexAny(pathPart, "?#"); idx >= 0 {
		pathPart = pathPart[:idx]
	}
	if strings.ContainsRune(pathPart, '\\') {
		return false
	}
	u, err := url.Parse(loc)
	return err == nil && u.Scheme == "" && u.Host == "" && u.User == nil
}

func isAllowedAbsoluteRedirect(loc string, allowedOrigins map[string]struct{}) bool {
	u, err := url.Parse(loc)
	if err != nil || u.Host == "" || u.User != nil {
		return false
	}
	if u.Scheme != SchemeHTTP && u.Scheme != SchemeHTTPS {
		return false
	}
	if strings.ContainsAny(u.Host, "\\@") {
		return false
	}
	origin := strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
	_, ok := allowedOrigins[origin]
	return ok
}
