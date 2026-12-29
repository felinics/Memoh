package clikit

import (
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
)

// NewTransport clones http.DefaultTransport and applies the TLS 1.3 hybrid
// post-quantum key exchange policy to outbound HTTPS connections.
// When baseURL targets a loopback plain-HTTP endpoint, Proxy is cleared so local
// credentials are never forwarded through an HTTP proxy.
// If http.DefaultTransport is not an *http.Transport, it is returned unchanged.
func NewTransport(baseURL string) http.RoundTripper {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return http.DefaultTransport
	}
	tr := base.Clone()
	tr.TLSClientConfig = kcrypto.ApplyOutboundTLS(tr.TLSClientConfig, kcrypto.TLSOptions{})
	if isLoopbackPlainHTTP(baseURL) {
		tr.Proxy = nil
	}
	return tr
}

func isLoopbackPlainHTTP(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !strings.EqualFold(u.Scheme, schemeHTTP) {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.Unmap().IsLoopback()
}
