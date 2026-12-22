package public

import (
	"net/netip"
	"strings"
)

const (
	maskedEmailLiteral = "***"
	rateLimitUnknownIP = "unknown"
)

// MaskEmail masks the local part of an email address for non-PII notifications and logs.
func MaskEmail(email string) string {
	local, domain, ok := strings.Cut(email, "@")
	if !ok || local == "" {
		return maskedEmailLiteral
	}
	for _, first := range local {
		return string(first) + maskedEmailLiteral + "@" + domain
	}
	return maskedEmailLiteral
}

// RateIPKey normalizes a client IP address for rate-limit bucketing, unmapping IPv4-mapped
// IPv6 addresses, stripping any IPv6 zone identifier, and falling back to "unknown" when
// ip is empty or cannot be parsed.
func RateIPKey(ip string) string {
	addr, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil {
		return rateLimitUnknownIP
	}
	return addr.WithZone("").Unmap().String()
}
