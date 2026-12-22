package httpkit

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpclient"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

const (
	maxUserAgentBytes         = 256
	maxAcceptLanguageBytes    = 256
	maxUpstreamRequestIDBytes = 64
	maxActOnBehalfOfBytes     = 128
)

// AuthResult carries the verified AuthContext and an optional deferred session activity callback.
type AuthResult struct {
	// Context is the verified principal and permission context resolved from the request.
	Context authctx.AuthContext
	// Activity is an optional deferred callback invoked at most once after authorization succeeds.
	Activity SessionActivityFunc
}

// Authenticator verifies an inbound HTTP request and returns its authenticated principal and optional deferred session activity callback.
type Authenticator interface {
	// Authenticate inspects r's credentials and returns the resolved AuthResult.
	Authenticate(r *http.Request) (AuthResult, error)
}

// AuthenticatorFunc adapts a stateless authentication function into an Authenticator with no deferred session activity.
type AuthenticatorFunc func(r *http.Request) (authctx.AuthContext, error)

// Authenticate implements Authenticator without attaching deferred session activity.
func (f AuthenticatorFunc) Authenticate(r *http.Request) (AuthResult, error) {
	ac, err := f(r)
	if err != nil {
		return AuthResult{}, err
	}
	return AuthResult{Context: ac}, nil
}

// ParseActOnBehalfOfHeader extracts and validates the optional X-Memoh-Act-On-Behalf-Of requester
// attribution header, rejecting duplicate headers, payloads longer than 128 bytes, malformed UTF-8,
// Unicode control characters (Cc), Unicode format characters (Cf, such as bidi overrides and
// zero-width joiners), or Unicode line/paragraph separators (Zl/Zp, U+2028/U+2029) that could spoof
// how the requester is displayed in audit views.
func ParseActOnBehalfOfHeader(r *http.Request) (string, error) {
	if r == nil {
		return "", nil
	}
	values := r.Header.Values(HeaderActOnBehalfOf)
	if len(values) == 0 {
		return "", nil
	}
	if len(values) > 1 {
		return "", apperr.FieldError(
			CodeInvalidActOnBehalfOfHeader,
			"multiple "+HeaderActOnBehalfOf+" headers are not allowed",
			HeaderActOnBehalfOf,
			apperr.ViolationInvalidFormat,
			"must not specify multiple header values",
		)
	}
	trimmed := strings.TrimSpace(values[0])
	if trimmed == "" {
		return "", nil
	}
	if len(trimmed) > maxActOnBehalfOfBytes {
		return "", apperr.FieldError(
			CodeInvalidActOnBehalfOfHeader,
			HeaderActOnBehalfOf+" exceeds 128 bytes",
			HeaderActOnBehalfOf,
			apperr.ViolationMaxLength,
			"must be at most 128 bytes",
		)
	}
	if !utf8.ValidString(trimmed) || strings.ContainsFunc(trimmed, isDisallowedAttributionRune) {
		return "", apperr.FieldError(
			CodeInvalidActOnBehalfOfHeader,
			HeaderActOnBehalfOf+" contains invalid characters",
			HeaderActOnBehalfOf,
			apperr.ViolationInvalidCharacters,
			"must be printable UTF-8 without control or format characters",
		)
	}
	return trimmed, nil
}

// isDisallowedAttributionRune reports whether r is a Unicode control (Cc), format (Cf), line separator (Zl),
// or paragraph separator (Zp) character, all of which are rejected in requester attribution to prevent
// audit display spoofing and log line injection.
func isDisallowedAttributionRune(r rune) bool {
	return unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp)
}

// Validate verifies every configured origin and trusted reverse-proxy CIDR prefix.
func (c EdgeConfig) Validate() error {
	var errs []error
	probe := http.NewCrossOriginProtection()
	for _, origin := range c.TrustedOrigins {
		if strings.TrimSpace(origin) == "" {
			errs = append(errs, errors.New("httpkit: trusted_origins must not contain empty origin"))
			continue
		}
		if err := probe.AddTrustedOrigin(origin); err != nil {
			errs = append(errs, fmt.Errorf("httpkit: invalid trusted origin %q: %w", origin, err))
		}
	}
	for _, rawCIDR := range c.TrustedProxyCIDRs {
		trimmed := strings.TrimSpace(rawCIDR)
		if trimmed == "" {
			errs = append(errs, errors.New("httpkit: trusted_proxy_cidrs must not contain empty CIDR"))
			continue
		}
		if _, err := netip.ParsePrefix(trimmed); err != nil {
			errs = append(errs, fmt.Errorf("httpkit: invalid trusted proxy CIDR %q: %w", rawCIDR, err))
		}
	}
	return errors.Join(errs...)
}

// ValidateEnv enforces environment-aware edge security invariants in addition to Validate.
// Outside development (!isDev), AllowLocalPlainHTTP must remain false so loopback sidecar proxies
// can never downgrade Secure cookies.
func (c EdgeConfig) ValidateEnv(isDev bool) error {
	return c.ValidateEnvWithTransport(isDev, false)
}

// ValidateEnvWithTransport enforces environment-aware edge security invariants in addition to Validate.
// When neither isDev nor allowPrivateNetwork is true, AllowLocalPlainHTTP must remain false.
func (c EdgeConfig) ValidateEnvWithTransport(isDev, allowPrivateNetwork bool) error {
	var errs []error
	if err := c.Validate(); err != nil {
		errs = append(errs, err)
	}
	if !isDev && !allowPrivateNetwork && c.AllowLocalPlainHTTP {
		errs = append(errs, errors.New("httpkit: allow_local_plain_http must not be enabled outside dev"))
	}
	return errors.Join(errs...)
}

func (c EdgeConfig) tenantHeader() string {
	if trimmed := strings.TrimSpace(c.TenantHeader); trimmed != "" {
		return trimmed
	}
	return DefaultTenantHeader
}

func authenticateEdgeRequest(
	ctx context.Context,
	rec *statusRecorder,
	r *http.Request,
	router *Router,
	authn Authenticator,
	we *telemetry.WideEvent,
	logger *slog.Logger,
	probe bool,
	start time.Time,
) (context.Context, bool) {
	if authn == nil {
		return ctx, false
	}
	skipCookie := router != nil && router.shouldSkipCookieAuth(r)
	if skipCookie && !hasExplicitBearerHeader(r) {
		scrubCredentialHeaders(r)
		return ctx, false
	}
	allowActivity := !skipCookie && (router == nil || !router.isPublicCacheable(r)) && !isPassiveSessionActivity(r)

	res, err := authn.Authenticate(r)
	if err != nil {
		return ctx, handleEdgeAuthError(ctx, rec, r, router, we, logger, probe, start, err)
	}
	if res.Context.Plane != "" && res.Context.Plane != authctx.PlaneAnonymous {
		ctx = authctx.WithContext(ctx, res.Context)
		stampWideEventAuth(we, res.Context)
		if allowActivity && res.Activity != nil {
			ctx = withSessionActivity(ctx, res.Activity, rec, logger)
		}
	}
	return ctx, false
}

func handleEdgeAuthError(
	ctx context.Context,
	rec *statusRecorder,
	r *http.Request,
	router *Router,
	we *telemetry.WideEvent,
	logger *slog.Logger,
	probe bool,
	start time.Time,
	err error,
) bool {
	we.Set("authn_rejected", true)
	if !shouldRejectAuthAtEdge(r, err) {
		return false
	}
	scrubCredentialHeaders(r)
	if isConnectEdgeRequest(router, r) {
		WriteConnectError(ctx, rec, r, err, 0)
	} else {
		WriteError(ctx, rec, err)
	}
	status := recordedHTTPStatus(rec)
	if !probe || status >= http.StatusBadRequest {
		we.Emit(ctx, logger, "http_request", status, time.Since(start))
	}
	return true
}

// stampWideEventAuth records the authenticated principal, credential kind, and staff provenance
// attributes on the request wide event.
func stampWideEventAuth(we *telemetry.WideEvent, ac authctx.AuthContext) {
	var actorIDStr, tenantIDStr string
	if ac.ActorID != uuid.Nil() {
		actorIDStr = ac.ActorID.String()
	}
	if ac.TenantID != uuid.Nil() {
		tenantIDStr = ac.TenantID.String()
	}
	we.SetAuth(string(ac.Plane), actorIDStr, tenantIDStr)
	if ac.CredentialKind != "" {
		we.SetCredentialKind(string(ac.CredentialKind))
	}
	if ac.Plane != authctx.PlaneStaff {
		return
	}
	if ac.ActOnBehalfOf != "" {
		we.Set("act_on_behalf_of", ac.ActOnBehalfOf)
	}
	if ac.IsBreakGlass {
		we.Set("is_break_glass", true)
	}
}

func scrubCredentialHeaders(r *http.Request) {
	r.Header.Del(HeaderCookie)
	r.Header.Del(HeaderAuthorization)
}

func hasExplicitBearerHeader(r *http.Request) bool {
	values := r.Header.Values(HeaderAuthorization)
	if len(values) > 1 {
		return true
	}
	for _, raw := range values {
		fields := strings.Fields(raw)
		if len(fields) > 0 && strings.EqualFold(fields[0], AuthSchemeBearer) {
			return true
		}
	}
	return false
}

func shouldRejectAuthAtEdge(r *http.Request, err error) bool {
	if err == nil {
		return false
	}
	if hasExplicitBearerHeader(r) {
		return true
	}
	ae, ok := errors.AsType[*apperr.Error](err)
	if !ok {
		return true
	}
	// Stale browser cookies must still fall back to anonymous on PLANE_PUBLIC endpoints, whereas
	// dependency outages, malformed X-Memoh-Tenant-ID headers, or wrong-plane denials reject immediately.
	return ae.Kind != apperr.KindUnauthenticated
}

func extractRequestMeta(r *http.Request, requestID, upstreamRequestID string, trustedProxies []netip.Prefix, allowLocalPlainHTTP bool) RequestMeta {
	return extractRequestMetaWithPolicy(r, requestID, upstreamRequestID, trustedProxies, allowLocalPlainHTTP, false)
}

func extractRequestMetaWithPolicy(
	r *http.Request,
	requestID string,
	upstreamRequestID string,
	trustedProxies []netip.Prefix,
	allowLocalPlainHTTP bool,
	allowPrivateNetworkPlainHTTP bool,
) RequestMeta {
	if r == nil {
		return RequestMeta{
			RequestID:         requestID,
			UpstreamRequestID: upstreamRequestID,
		}
	}
	clientIP, clientAddr, clientValid := resolveClientIP(r, trustedProxies)
	host := resolveRequestHost(r, trustedProxies)
	ua := truncateUTF8Bytes(strings.TrimSpace(r.Header.Get(HeaderUserAgent)), maxUserAgentBytes)
	al := truncateUTF8Bytes(strings.TrimSpace(r.Header.Get(HeaderAcceptLanguage)), maxAcceptLanguageBytes)
	localPlain := (allowLocalPlainHTTP && isLocalPlainHTTP(r) && (!clientValid || clientAddr.IsLoopback())) ||
		(allowPrivateNetworkPlainHTTP && isPrivateNetworkPlainHTTP(r, clientAddr, clientValid))
	return RequestMeta{
		RequestID:         requestID,
		UpstreamRequestID: upstreamRequestID,
		ClientIP:          clientIP,
		Host:              host,
		UserAgent:         ua,
		AcceptLanguage:    al,
		LocalPlainHTTP:    localPlain,
	}
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		cut = i
	}
	return s[:cut]
}

func parseTrustedProxyCIDRs(cidrs []string) []netip.Prefix {
	if len(cidrs) == 0 {
		return nil
	}
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, rawCIDR := range cidrs {
		if pfx, err := netip.ParsePrefix(strings.TrimSpace(rawCIDR)); err == nil {
			out = append(out, pfx)
		}
	}
	return out
}

func parsePeerAddr(remoteAddr string) (string, netip.Addr, bool) {
	raw := strings.TrimSpace(remoteAddr)
	if host, _, err := net.SplitHostPort(raw); err == nil {
		raw = host
	}
	addr, err := netip.ParseAddr(strings.Trim(raw, "[]"))
	if err != nil {
		return raw, netip.Addr{}, false
	}
	addr = addr.Unmap()
	return addr.String(), addr, true
}

func isTrustedProxy(addr netip.Addr, proxies []netip.Prefix) bool {
	if !addr.IsValid() || len(proxies) == 0 {
		return false
	}
	unmapped := addr.Unmap()
	for _, pfx := range proxies {
		if pfx.Contains(addr) || pfx.Contains(unmapped) {
			return true
		}
	}
	return false
}

func resolveClientIP(r *http.Request, trustedProxies []netip.Prefix) (string, netip.Addr, bool) {
	peerIP, peerAddr, peerValid := parsePeerAddr(r.RemoteAddr)
	if !peerValid || !isTrustedProxy(peerAddr, trustedProxies) {
		return peerIP, peerAddr, peerValid
	}
	hops := splitForwardedForHops(r.Header.Values(HeaderForwardedFor))
	for _, hop := range slices.Backward(hops) {
		hopAddr, ok := parseForwardedIP(hop)
		if !ok {
			// Fail closed on malformed proxy hops instead of trusting client-controlled prefix entries.
			return peerIP, peerAddr, true
		}
		if !isTrustedProxy(hopAddr, trustedProxies) {
			return hopAddr.String(), hopAddr, true
		}
	}
	return peerIP, peerAddr, true
}

func resolveRequestHost(r *http.Request, trustedProxies []netip.Prefix) string {
	if r == nil {
		return ""
	}
	_, peerAddr, peerValid := parsePeerAddr(r.RemoteAddr)
	if peerValid && isTrustedProxy(peerAddr, trustedProxies) {
		if host, ok := resolveForwardedHost(r.Header.Values(HeaderForwardedHost)); ok {
			return host
		}
	}
	host, ok := normalizeHostCandidate(r.Host)
	if !ok {
		return ""
	}
	return strings.ToLower(strings.TrimSuffix(host, "."))
}

func resolveForwardedHost(values []string) (string, bool) {
	hops := splitForwardedForHops(values)
	if len(hops) == 0 {
		return "", false
	}
	host, ok := normalizeHostCandidate(hops[len(hops)-1])
	if !ok {
		return "", false
	}
	return strings.ToLower(strings.TrimSuffix(host, ".")), true
}

func splitForwardedForHops(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	var hops []string
	for _, v := range values {
		for part := range strings.SplitSeq(v, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				hops = append(hops, trimmed)
			}
		}
	}
	return hops
}

func parseForwardedIP(raw string) (netip.Addr, bool) {
	trimmed := strings.Trim(strings.TrimSpace(raw), "[]")
	if trimmed == "" {
		return netip.Addr{}, false
	}
	addr, err := netip.ParseAddr(trimmed)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

func resolveEdgeRequestID(r *http.Request, trustedProxies []netip.Prefix) (string, string) {
	if r == nil {
		return telemetry.NewRequestID().String(), ""
	}
	_, peerAddr, peerValid := parsePeerAddr(r.RemoteAddr)
	if !peerValid || !isTrustedProxy(peerAddr, trustedProxies) {
		return telemetry.NewRequestID().String(), ""
	}
	return resolveTrustedRequestID(r.Header.Get(HeaderRequestID))
}

func resolveInternalRequestID(r *http.Request) (string, string) {
	if r == nil {
		return telemetry.NewRequestID().String(), ""
	}
	return resolveTrustedRequestID(r.Header.Get(HeaderRequestID))
}

func resolveTrustedRequestID(raw string) (string, string) {
	if id, err := telemetry.ParseRequestID(raw); err == nil {
		return id.String(), ""
	}
	reqID := telemetry.NewRequestID().String()
	if strings.HasPrefix(strings.ToLower(raw), telemetry.RequestIDPrefix+"_") {
		return reqID, ""
	}
	if isValidUpstreamRequestID(raw) {
		return reqID, raw
	}
	return reqID, ""
}

func isValidUpstreamRequestID(raw string) bool {
	if len(raw) == 0 || len(raw) > maxUpstreamRequestIDBytes {
		return false
	}
	for i := range len(raw) {
		b := raw[i]
		isAlpha := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
		isDigit := b >= '0' && b <= '9'
		if !isAlpha && !isDigit && b != '.' && b != '_' && b != '-' {
			return false
		}
	}
	return true
}

func isLocalPlainHTTP(r *http.Request) bool {
	if r == nil || r.TLS != nil || strings.EqualFold(r.URL.Scheme, SchemeHTTPS) || strings.EqualFold(r.Header.Get(HeaderForwardedProto), SchemeHTTPS) {
		return false
	}
	if meta, ok := r.Context().Value(requestMetaKey{}).(RequestMeta); ok && !meta.LocalPlainHTTP {
		return false
	}
	_, remoteAddr, ok := parsePeerAddr(r.RemoteAddr)
	if !ok || !remoteAddr.IsLoopback() {
		return false
	}
	return httpclient.IsLoopbackHost(r.Host)
}

func isPrivateNetworkPlainHTTP(r *http.Request, clientAddr netip.Addr, clientValid bool) bool {
	if !isPlainHTTPPrivateOrLoopbackPeer(r) {
		return false
	}
	return !clientValid || isLocalOrPrivateAddr(clientAddr)
}

func isPlainHTTPPrivateOrLoopbackPeer(r *http.Request) bool {
	if r == nil || r.TLS != nil || strings.EqualFold(r.URL.Scheme, SchemeHTTPS) || strings.EqualFold(r.Header.Get(HeaderForwardedProto), SchemeHTTPS) {
		return false
	}
	if meta, ok := r.Context().Value(requestMetaKey{}).(RequestMeta); ok && !meta.LocalPlainHTTP {
		return false
	}
	_, remoteAddr, ok := parsePeerAddr(r.RemoteAddr)
	if !ok || !isLocalOrPrivateAddr(remoteAddr) {
		return false
	}
	return isPrivateNetworkHost(r.Host) && hasOnlyPrivateForwardedHosts(r)
}

func hasOnlyPrivateForwardedHosts(r *http.Request) bool {
	values := r.Header.Values(HeaderForwardedHost)
	if len(values) == 0 {
		return true
	}
	for _, raw := range values {
		for part := range strings.SplitSeq(raw, ",") {
			if !isPrivateNetworkHost(part) {
				return false
			}
		}
	}
	return true
}

func isPrivateNetworkHost(rawHost string) bool {
	host, ok := normalizeHostCandidate(rawHost)
	if !ok {
		return false
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Zone() == "" && isLocalOrPrivateAddr(addr)
	}
	return isPrivateNetworkDNSName(host)
}

func normalizeHostCandidate(rawHost string) (string, bool) {
	trimmed := strings.TrimSpace(rawHost)
	if trimmed == "" || strings.ContainsAny(trimmed, " \t\r\n/@\\") {
		return "", false
	}
	host := trimmed
	switch {
	case strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]"):
		host = trimmed[1 : len(trimmed)-1]
	default:
		if splitHost, port, err := net.SplitHostPort(trimmed); err == nil {
			if port == "" {
				return "", false
			}
			host = splitHost
		} else if strings.Contains(trimmed, ":") {
			if _, parseErr := netip.ParseAddr(trimmed); parseErr != nil {
				return "", false
			}
		}
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return "", false
	}
	return host, true
}

func isPrivateNetworkDNSName(raw string) bool {
	lower := strings.ToLower(strings.TrimSuffix(raw, "."))
	if !isValidDNSNameSyntax(lower) {
		return false
	}
	if !strings.Contains(lower, ".") {
		_, err := strconv.ParseUint(lower, 0, 64)
		return err != nil
	}
	if lower == "home.arpa" {
		return true
	}
	for _, suffix := range []string{".localhost", ".local", ".lan", ".home.arpa", ".internal"} {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

func isValidDNSNameSyntax(lower string) bool {
	if lower == "" || strings.HasPrefix(lower, ".") || strings.HasSuffix(lower, ".") || strings.Contains(lower, "..") {
		return false
	}
	for i := range len(lower) {
		c := lower[i]
		isAlpha := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isAlpha && !isDigit && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

func isLocalOrPrivateAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	unmapped := addr.Unmap()
	return unmapped.IsLoopback() || unmapped.IsPrivate() || unmapped.IsLinkLocalUnicast()
}
