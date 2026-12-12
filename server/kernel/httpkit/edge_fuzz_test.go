package httpkit

import (
	"crypto/tls"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

func FuzzEdgeOriginAndForwardedHeaders(f *testing.F) {
	trustedProxies := parseTrustedProxyCIDRs([]string{
		"10.0.0.0/8",
		"172.16.0.0/12",
		"fd00::/8",
		"127.0.0.1/32",
	})
	allowedRedirects := map[string]struct{}{
		"https://app.example.com": {},
		"http://localhost:3000":   {},
	}

	seeds := []struct {
		origin string
		xff    string
		proto  string
		host   string
		remote string
		path   string
	}{
		{"https://app.example.com", "203.0.113.5, 172.16.0.10", "https", "api.example.com", "10.0.0.1:443", "/dashboard"},
		{"  HTTPS://App.Example.COM:8443/  ", "198.51.100.1;203.0.113.9, 10.0.0.2", "http", "localhost:18080", "127.0.0.1:54321", "/settings?tab=keys#top"},
		{"http://localhost:3000", "", "", "localhost:3000", "127.0.0.1:44000", "http://localhost:3000/callback?code=1"},
		{"http://[::1]:8080/", "2001:db8::99, fd00::2", "https", "[::1]:8080", "[fd00::1]:443", "https://app.example.com/auth/done"},
		{"https://[2001:db8::1]:443", "203.0.113.42, 172.16.1.2", "HTTPS", "api.example.com", "[::ffff:10.0.0.5]:443", "/"},
		{"", "203.0.113.5, bogus-hop, 10.0.0.2", "http", "localhost:18080", "10.0.0.1:443", ""},
		{"   ", "10.0.0.9, 172.16.0.2", "http", "api.example.com", "10.0.0.1:443", "//evil.example"},
		{"ftp://example.com", "127.0.0.1", "http", "localhost:18080", "198.51.100.77:54321", "/\\evil.example"},
		{"javascript:alert(1)", "127.0.0.1", "http", "localhost:18080", "10.0.0.1:443", "\\evil.example"},
		{"https://", "203.0.113.88", "http", "localhost:18080", "127.0.0.1:54321", "javascript:alert(1)"},
		{"https://:443", "for=192.0.2.60;proto=https", "https", "example.com:443", "10.0.0.2:80", "https://evil.example/phish"},
		{"https://user:pass@example.com", ",, , 203.0.113.10 , ", "http", "127.0.0.1:8080", "127.0.0.1:50000", "https://app.example.com@evil.example"},
		{"https://example.com/path", "[::ffff:198.51.100.20]", "http", "[::1]:8080", "[::1]:54321", "https://app.example.com\\@evil.example"},
		{"https://example.com?a=1", "203.0.113.1\r\nX-Injected: 1", "https\r\nX-Bad: 1", "evil.example\r\n", "10.0.0.1:443", "/app\r\nSet-Cookie: a=1"},
		{"https://example.com?", "203.0.113.1\x00", "http\x00", "localhost\x00:80", "not-an-ip", "/app\x00evil"},
		{"https://example.com#frag", "", "", "", "", "/app with space"},
		{"https://example.com#", "", "", "", "", "/foo\\bar"},
		{"http://example.com%2fpath", "", "", "", "", "/%2f/evil.example"},
		{"http://example.com%0d%0aSet-Cookie:a=1", "", "", "", "", "/%5cevil.example"},
		{"http://example.com\\evil.example", "", "", "", "", "data:text/html,<script>alert(1)</script>"},
		{"http://exa mple.com", "", "", "", "", "req-valid-id_123.abc"},
		{"https://example.com\r\nX-Injected: 1", "", "", "", "", strings.Repeat("r", 200)},
		{"https://example.com\x00.evil.example", "", "", "", "", "bad\treq\nid"},
		{"https://\u0435xample.com", strings.Repeat("10.0.0.1, ", 200) + "203.0.113.7", "HTTP", "sub.localhost:9000", "10.0.0.1:443", "https://APP.EXAMPLE.COM/login"},
		{"not-a-url", strings.Repeat("A", 1024), strings.Repeat("B", 512), strings.Repeat("h", 512), "10.0.0.1", strings.Repeat("/a", 300)},
	}
	for _, s := range seeds {
		f.Add(s.origin, s.xff, s.proto, s.host, s.remote, s.path)
	}

	f.Fuzz(func(t *testing.T, rawOrigin, rawXFF, rawProto, rawHost, rawRemote, rawPath string) {
		assertOriginInvariants(t, rawOrigin)
		assertRequestIDInvariants(t, rawPath)
		assertRequestIDInvariants(t, rawOrigin)
		assertForwardedMetaInvariants(t, trustedProxies, rawOrigin, rawXFF, rawProto, rawHost, rawRemote, rawPath)
		assertRedirectInvariants(t, rawPath, allowedRedirects)

		_ = EdgeConfig{
			TrustedOrigins:    []string{rawOrigin},
			TrustedProxyCIDRs: []string{rawRemote},
		}.Validate()
	})
}

func assertOriginInvariants(t *testing.T, rawOrigin string) {
	t.Helper()

	origin, err := ParseOrigin(rawOrigin)
	if err != nil {
		return
	}
	if !strings.HasPrefix(origin, SchemeHTTP+"://") && !strings.HasPrefix(origin, SchemeHTTPS+"://") {
		t.Fatalf("ParseOrigin(%q) = %q has non-http(s) scheme", rawOrigin, origin)
	}
	if strings.ContainsAny(origin, "\r\n\x00\t ?#@\\") {
		t.Fatalf("ParseOrigin(%q) = %q contains forbidden delimiter or control byte", rawOrigin, origin)
	}
	if strings.ToLower(origin) != origin {
		t.Fatalf("ParseOrigin(%q) = %q is not lowercase canonical", rawOrigin, origin)
	}
	u, parseErr := url.Parse(origin)
	if parseErr != nil {
		t.Fatalf("ParseOrigin(%q) = %q failed url.Parse: %v", rawOrigin, origin, parseErr)
	}
	if (u.Scheme != SchemeHTTP && u.Scheme != SchemeHTTPS) || u.Host == "" || u.Hostname() == "" || u.User != nil {
		t.Fatalf("ParseOrigin(%q) = %q produced invalid parsed origin %+v", rawOrigin, origin, u)
	}
	if u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" {
		t.Fatalf("ParseOrigin(%q) = %q retained path/query/fragment: %+v", rawOrigin, origin, u)
	}
	second, err2 := ParseOrigin(origin)
	if err2 != nil || second != origin {
		t.Fatalf("ParseOrigin not idempotent: ParseOrigin(%q) = %q, second = (%q, %v)", rawOrigin, origin, second, err2)
	}
}

func assertRequestIDInvariants(t *testing.T, rawID string) {
	t.Helper()

	reqID, upstreamID := resolveTrustedRequestID(rawID)
	if _, err := telemetry.ParseRequestID(reqID); err != nil {
		t.Fatalf("resolveTrustedRequestID(%q) minted invalid req_ ID %q: %v", rawID, reqID, err)
	}
	if upstreamID != "" && !isValidUpstreamRequestID(upstreamID) {
		t.Fatalf("resolveTrustedRequestID(%q) accepted invalid upstream ID %q", rawID, upstreamID)
	}
	if again, againUpstream := resolveTrustedRequestID(reqID); again != reqID || againUpstream != "" {
		t.Fatalf("resolveTrustedRequestID not idempotent on valid req_ ID: %q -> (%q, %q)", reqID, again, againUpstream)
	}
}

func assertForwardedMetaInvariants(
	t *testing.T,
	trustedProxies []netip.Prefix,
	rawOrigin, rawXFF, rawProto, rawHost, rawRemote, rawPath string,
) {
	t.Helper()

	hdr := make(http.Header)
	if rawXFF != "" {
		for part := range strings.SplitSeq(rawXFF, ";") {
			hdr.Add(HeaderForwardedFor, part)
		}
	}
	if rawProto != "" {
		hdr.Set(HeaderForwardedProto, rawProto)
	}
	hdr.Set(HeaderRequestID, rawPath)
	hdr.Set(HeaderUserAgent, rawOrigin+rawXFF)
	hdr.Set(HeaderAcceptLanguage, rawProto+","+rawHost)

	req := &http.Request{
		Method:     http.MethodGet,
		URL:        &url.URL{Scheme: SchemeHTTP, Path: "/v1/edge"},
		Host:       rawHost,
		RemoteAddr: rawRemote,
		Header:     hdr,
	}

	reqID, upstreamReqID := resolveEdgeRequestID(req, trustedProxies)
	metaProd := extractRequestMeta(req, reqID, upstreamReqID, trustedProxies, false)
	metaDev := extractRequestMeta(req, reqID, upstreamReqID, trustedProxies, true)
	metaNoProxy := extractRequestMeta(req, reqID, "", nil, true)

	if metaProd.LocalPlainHTTP {
		t.Fatalf("AllowLocalPlainHTTP=false unexpectedly yielded LocalPlainHTTP=true: %+v", metaProd)
	}
	if len(metaProd.UserAgent) > maxUserAgentBytes || len(metaProd.AcceptLanguage) > maxAcceptLanguageBytes {
		t.Fatalf("RequestMeta exceeded header bounds: ua=%d al=%d", len(metaProd.UserAgent), len(metaProd.AcceptLanguage))
	}
	if metaProd.RequestID != reqID || metaDev.RequestID != reqID {
		t.Fatalf("RequestMeta dropped request ID %q", reqID)
	}
	if strings.EqualFold(rawProto, SchemeHTTPS) && metaDev.LocalPlainHTTP {
		t.Fatalf("X-Forwarded-Proto=%q must never allow LocalPlainHTTP=true", rawProto)
	}

	tlsReq := req.Clone(t.Context())
	tlsReq.TLS = &tls.ConnectionState{}
	if metaTLS := extractRequestMeta(tlsReq, reqID, upstreamReqID, trustedProxies, true); metaTLS.LocalPlainHTTP {
		t.Fatalf("TLS request must never yield LocalPlainHTTP=true: %+v", metaTLS)
	}

	peerIP, peerAddr, peerValid := parsePeerAddr(rawRemote)
	if metaNoProxy.ClientIP != peerIP {
		t.Fatalf("nil trustedProxies must use peerIP %q, got %q", peerIP, metaNoProxy.ClientIP)
	}
	if !peerValid || !isTrustedProxy(peerAddr, trustedProxies) {
		if metaProd.ClientIP != peerIP {
			t.Fatalf("untrusted peer %q must ignore X-Forwarded-For, got %q", peerIP, metaProd.ClientIP)
		}
	} else {
		resolvedAddr, parseErr := netip.ParseAddr(metaProd.ClientIP)
		if parseErr != nil {
			t.Fatalf("trusted peer %q produced non-IP ClientIP %q: %v", peerIP, metaProd.ClientIP, parseErr)
		}
		if metaDev.LocalPlainHTTP && (!peerAddr.IsLoopback() || !resolvedAddr.IsLoopback()) {
			t.Fatalf("LocalPlainHTTP=true with non-loopback peer=%q or client=%q", peerAddr, resolvedAddr)
		}
	}
}

func assertRedirectInvariants(t *testing.T, rawPath string, allowedOrigins map[string]struct{}) {
	t.Helper()

	if !isAllowedRedirectLocation(rawPath, allowedOrigins) {
		return
	}
	if rawPath == "" || hasControlChar(rawPath) {
		t.Fatalf("isAllowedRedirectLocation accepted empty or control-containing target %q", rawPath)
	}
	if strings.HasPrefix(rawPath, "//") || strings.HasPrefix(rawPath, "/\\") || strings.HasPrefix(rawPath, "\\") {
		t.Fatalf("isAllowedRedirectLocation accepted protocol-relative or backslash target %q", rawPath)
	}
	u, err := url.Parse(rawPath)
	if err != nil {
		t.Fatalf("isAllowedRedirectLocation accepted unparseable target %q: %v", rawPath, err)
	}
	if u.User != nil {
		t.Fatalf("isAllowedRedirectLocation accepted target with userinfo %q", rawPath)
	}
	if strings.HasPrefix(rawPath, "/") {
		if u.Scheme != "" || u.Host != "" {
			t.Fatalf("relative redirect %q resolved scheme=%q host=%q", rawPath, u.Scheme, u.Host)
		}
		return
	}
	if (u.Scheme != SchemeHTTP && u.Scheme != SchemeHTTPS) || u.Host == "" || strings.ContainsAny(u.Host, "\\@") {
		t.Fatalf("absolute redirect %q has unsafe scheme/host: %+v", rawPath, u)
	}
	origin := strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
	if _, ok := allowedOrigins[origin]; !ok {
		t.Fatalf("absolute redirect %q escaped allowed origins with %q", rawPath, origin)
	}
}
