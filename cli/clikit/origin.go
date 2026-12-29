package clikit

import (
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"github.com/felinics/memoh/v2/server/kernel/typeid"
)

const (
	maxWorkspaceOriginLen = 2048
	defaultHTTPSPort      = "443"
	maxTCPPort            = 65535
	maxDNSNameLen         = 253
	maxDNSLabelLen        = 63
)

type workspaceTeamPrefix struct{}

func (workspaceTeamPrefix) Prefix() string { return "tnt" }

// ParseWorkspaceOrigin normalizes an HTTPS or loopback HTTP server origin.
// It rejects credentials, non-root paths, queries, fragments, non-ASCII or shell
// metacharacters, unspecified IP addresses (including IPv4-mapped IPv6),
// non-canonical IPv4 forms, and invalid ports. Returned errors never echo raw input.
func ParseWorkspaceOrigin(raw string) (string, error) {
	u, err := parseOrigin(raw)
	if err != nil {
		return "", err
	}
	port := u.Port()
	if !isValidOriginPort(port) {
		return "", invalidWorkspaceOriginError()
	}
	bracketed := strings.HasPrefix(u.Host, "[")
	if bracketed && port == "" && !strings.HasSuffix(u.Host, "]") {
		return "", invalidWorkspaceOriginError()
	}
	host, ok := normalizeWorkspaceHost(u.Hostname(), bracketed)
	if !ok {
		return "", invalidWorkspaceOriginError()
	}
	defaultPort := defaultHTTPSPort
	if u.Scheme == "http" {
		addr, _ := netip.ParseAddr(u.Hostname())
		if host != "localhost" && !addr.Unmap().IsLoopback() {
			return "", invalidWorkspaceOriginError()
		}
		defaultPort = "80"
	}
	origin := u.Scheme + "://" + host
	if port != "" && port != defaultPort {
		origin += ":" + port
	}
	return origin, nil
}

// ParseWorkspaceTeam strictly validates a canonical team tenant ID ("tnt_<base32>").
// Returned errors never echo raw input.
func ParseWorkspaceTeam(raw string) (string, error) {
	id, err := typeid.ParseStrict[workspaceTeamPrefix](raw)
	if err != nil || id.String() != raw {
		return "", UsageWithHint(
			"invalid --team value",
			"pass a canonical team tenant ID (tnt_...)",
		)
	}
	return id.String(), nil
}

func parseOrigin(raw string) (*url.URL, error) {
	if raw == "" || len(raw) > maxWorkspaceOriginLen || !isSafeOriginChars(raw) {
		return nil, invalidWorkspaceOriginError()
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != schemeHTTPS && u.Scheme != "http") || u.Opaque != "" || u.User != nil {
		return nil, invalidWorkspaceOriginError()
	}
	if !hasOriginOnlyComponents(u) {
		return nil, invalidWorkspaceOriginError()
	}
	return u, nil
}

func hasOriginOnlyComponents(u *url.URL) bool {
	if u.Host == "" || strings.HasSuffix(u.Host, ":") || strings.Contains(u.Host, "][") {
		return false
	}
	if (u.Path != "" && u.Path != "/") || u.RawPath != "" {
		return false
	}
	return !u.ForceQuery && u.RawQuery == "" && u.Fragment == "" && u.RawFragment == ""
}

func invalidWorkspaceOriginError() error {
	return UsageWithHint(
		"invalid --server value",
		"pass a trusted https://host[:port] or loopback HTTP origin without credentials, path, query, or fragment",
	)
}

func isSafeOriginChars(s string) bool {
	for i := range len(s) {
		if !isOriginByte(s[i]) {
			return false
		}
	}
	return true
}

func isOriginByte(c byte) bool {
	if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
		return true
	}
	return strings.IndexByte(".-:/[]", c) >= 0
}

func isValidOriginPort(raw string) bool {
	if raw == "" {
		return true
	}
	if raw[0] == '0' {
		return false
	}
	port, err := strconv.Atoi(raw)
	return err == nil && port >= 1 && port <= maxTCPPort
}

func normalizeWorkspaceHost(raw string, bracketed bool) (string, bool) {
	lower := strings.ToLower(raw)
	if bracketed {
		addr, err := netip.ParseAddr(lower)
		if err != nil || !addr.Is6() || addr.Zone() != "" || addr.Unmap().IsUnspecified() {
			return "", false
		}
		return "[" + addr.String() + "]", true
	}
	if addr, err := netip.ParseAddr(lower); err == nil {
		if !addr.Is4() || addr.IsUnspecified() {
			return "", false
		}
		return addr.String(), true
	}
	if !isValidDNSName(lower) {
		return "", false
	}
	return lower, true
}

func isValidDNSName(host string) bool {
	if host == "" || len(host) > maxDNSNameLen || strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") {
		return false
	}
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if !isValidDNSLabel(label) {
			return false
		}
	}
	return strings.ContainsAny(labels[len(labels)-1], "abcdefghijklmnopqrstuvwxyz")
}

func isValidDNSLabel(label string) bool {
	if label == "" || len(label) > maxDNSLabelLen {
		return false
	}
	if !isLowerAlnum(label[0]) || !isLowerAlnum(label[len(label)-1]) {
		return false
	}
	for i := range len(label) {
		if !isLowerAlnum(label[i]) && label[i] != '-' {
			return false
		}
	}
	return true
}

func isLowerAlnum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
}
