package authctx

import (
	"context"
	"net/netip"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	ipv4MaskPrefixBits     = 24
	ipv6MaskPrefixBits     = 48
	maxUserAgentSummaryLen = 120
)

// ClientMeta carries sanitized network client metadata extracted at the HTTP edge
// for transport-agnostic downstream consumers such as security event recorders.
type ClientMeta struct {
	// ClientIP is the parsed remote client IP address without port.
	ClientIP string
	// UserAgent is the bounded inbound User-Agent header value.
	UserAgent string
}

type clientMetaKey struct{}

// WithClientMeta attaches ClientMeta onto ctx.
func WithClientMeta(ctx context.Context, meta ClientMeta) context.Context {
	return context.WithValue(ctx, clientMetaKey{}, meta)
}

// ClientMetaFromContext extracts ClientMeta from ctx, returning a zero value if absent.
func ClientMetaFromContext(ctx context.Context) ClientMeta {
	if ctx == nil {
		return ClientMeta{}
	}
	meta, _ := ctx.Value(clientMetaKey{}).(ClientMeta)
	return meta
}

// MaskIP masks an IP address to a /24 (IPv4) or /48 (IPv6) CIDR prefix after unmapping
// IPv4-mapped IPv6 addresses and stripping any IPv6 zone identifier. It returns an empty
// string when ip is empty or cannot be parsed as a valid IP address.
func MaskIP(ip string) string {
	addr, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil {
		return ""
	}
	addr = addr.WithZone("").Unmap()
	bits := ipv6MaskPrefixBits
	if addr.Is4() {
		bits = ipv4MaskPrefixBits
	}
	return netip.PrefixFrom(addr, bits).Masked().String()
}

// SummarizeUserAgent removes Unicode control characters and truncates raw to at most
// 120 UTF-8 bytes without splitting multi-byte runes.
func SummarizeUserAgent(raw string) string {
	var out strings.Builder
	out.Grow(min(len(raw), maxUserAgentSummaryLen))
	for _, r := range raw {
		if unicode.IsControl(r) {
			continue
		}
		if out.Len()+utf8.RuneLen(r) > maxUserAgentSummaryLen {
			break
		}
		out.WriteRune(r)
	}
	return out.String()
}
