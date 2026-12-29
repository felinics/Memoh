// Package releasesource defines the publisher URL contract shared by packaging and launch.
package releasesource

import (
	"net/netip"
	"net/url"
	"path"
	"strings"
	"unicode"
)

// Parse accepts an HTTPS manifest file or an HTTP file on the local machine.
func Parse(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Path == "" || u.Path == "/" ||
		u.RawPath != "" || path.Clean(u.Path) != u.Path || strings.ContainsAny(raw, "?#'\"\\") ||
		strings.IndexFunc(raw, unicode.IsSpace) != -1 {
		return nil, false
	}
	addr, _ := netip.ParseAddr(u.Hostname())
	local := addr.Unmap().IsLoopback() || strings.EqualFold(u.Hostname(), "localhost")
	return u, u.Scheme == "https" || u.Scheme == "http" && local
}
