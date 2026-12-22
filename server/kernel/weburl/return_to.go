package weburl

import (
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// MaxRelativePathLength caps accepted and emitted relative paths in bytes.
	MaxRelativePathLength = 2048

	syntheticOriginScheme = "https"
	syntheticOriginHost   = "local.invalid"
)

var syntheticOrigin = &url.URL{
	Scheme: syntheticOriginScheme,
	Host:   syntheticOriginHost,
}

// SanitizeRelativePath validates raw as a safe same-origin relative path using net/url.
// It requires a single leading '/', rejects protocol-relative prefixes, backslashes,
// schemes, hosts, userinfo, control characters, path traversal segments, and any path
// matching a prefix in blockedPrefixes (case-insensitive exact match or "<prefix>/..." subtree),
// preserves EscapedPath, RawQuery, and EscapedFragment, and fails closed to "/".
func SanitizeRelativePath(raw string, blockedPrefixes ...string) string {
	if len(raw) > MaxRelativePathLength || !utf8.ValidString(raw) || strings.ContainsFunc(raw, isControlRune) {
		return RootPath
	}
	trimmed := strings.Trim(raw, " ")
	if !isSafeRawRelativePath(trimmed) {
		return RootPath
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || !isSafeParsedRelativePath(parsed, trimmed, blockedPrefixes) {
		return RootPath
	}
	return formatSafeRelativePath(parsed)
}

func isSafeRawRelativePath(trimmed string) bool {
	if trimmed == "" || !hasSingleLeadingSlash(trimmed) || strings.ContainsRune(trimmed, '\\') {
		return false
	}
	return !strings.ContainsFunc(trimmed, isUnsafeRelativePathRune)
}

func isSafeParsedRelativePath(u *url.URL, raw string, blockedPrefixes []string) bool {
	if u.IsAbs() || u.Scheme != "" || u.Host != "" || u.User != nil || u.Opaque != "" {
		return false
	}
	if !hasSingleLeadingSlash(u.Path) || strings.ContainsRune(u.Path, '\\') {
		return false
	}
	if strings.ContainsFunc(u.Path, isControlRune) || strings.ContainsFunc(u.Fragment, isControlRune) {
		return false
	}
	if hasTraversalSegment(u.Path) || matchesBlockedPrefix(u.Path, blockedPrefixes) {
		return false
	}
	resolved, err := syntheticOrigin.Parse(raw)
	if err != nil {
		return false
	}
	return resolved.Scheme == syntheticOriginScheme && resolved.Host == syntheticOriginHost && resolved.User == nil
}

func formatSafeRelativePath(u *url.URL) string {
	out := u.EscapedPath()
	if !hasSingleLeadingSlash(out) {
		return RootPath
	}
	if u.RawQuery != "" {
		out += "?" + u.RawQuery
	}
	if frag := u.EscapedFragment(); frag != "" {
		out += "#" + frag
	}
	if len(out) > MaxRelativePathLength || strings.ContainsFunc(out, isUnsafeRelativePathRune) {
		return RootPath
	}
	return out
}

func hasSingleLeadingSlash(s string) bool {
	return strings.HasPrefix(s, "/") && !strings.HasPrefix(s, "//")
}

func hasTraversalSegment(p string) bool {
	for seg := range strings.SplitSeq(p, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func matchesBlockedPrefix(p string, blockedPrefixes []string) bool {
	if len(blockedPrefixes) == 0 {
		return false
	}
	lower := strings.ToLower(p)
	for _, raw := range blockedPrefixes {
		prefix := strings.ToLower(strings.TrimRight(strings.TrimSpace(raw), "/"))
		if prefix == "" || !hasSingleLeadingSlash(prefix) {
			continue
		}
		if lower == prefix || strings.HasPrefix(lower, prefix+"/") {
			return true
		}
	}
	return false
}

func isControlRune(r rune) bool {
	return r <= 0x1f || r == 0x7f || unicode.IsControl(r)
}

func isUnsafeRelativePathRune(r rune) bool {
	return r <= 0x20 || r == 0x7f || unicode.IsSpace(r) || unicode.IsControl(r)
}
