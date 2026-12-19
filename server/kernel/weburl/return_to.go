package weburl

import (
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// MaxReturnToLength caps accepted and emitted return_to paths in bytes.
	MaxReturnToLength = 2048

	syntheticOriginScheme = "https"
	syntheticOriginHost   = "local.invalid"
	authPrefixLogin       = "/login"
	authPrefixLogout      = "/logout"
	authPrefixSignupDone  = "/signup/complete"
	authPrefixAuth        = "/auth"
)

var syntheticOrigin = &url.URL{
	Scheme: syntheticOriginScheme,
	Host:   syntheticOriginHost,
}

// SanitizeReturnTo validates raw as a safe same-origin relative path using net/url.
// It requires a single leading '/', rejects protocol-relative prefixes, backslashes,
// schemes, hosts, userinfo, control characters, path traversal segments, and auth-loop
// prefixes (/login, /logout, /signup/complete, /auth/), preserves EscapedPath, RawQuery,
// and EscapedFragment, and fails closed to "/".
func SanitizeReturnTo(raw string) string {
	if len(raw) > MaxReturnToLength || !utf8.ValidString(raw) || strings.ContainsFunc(raw, isControlRune) {
		return RootPath
	}
	trimmed := strings.Trim(raw, " ")
	if !isSafeRawReturnTo(trimmed) {
		return RootPath
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || !isSafeParsedReturnTo(parsed, trimmed) {
		return RootPath
	}
	return formatSafeReturnTo(parsed)
}

func isSafeRawReturnTo(trimmed string) bool {
	if trimmed == "" || !hasSingleLeadingSlash(trimmed) || strings.ContainsRune(trimmed, '\\') {
		return false
	}
	return !strings.ContainsFunc(trimmed, isUnsafeReturnToRune)
}

func isSafeParsedReturnTo(u *url.URL, raw string) bool {
	if u.IsAbs() || u.Scheme != "" || u.Host != "" || u.User != nil || u.Opaque != "" {
		return false
	}
	if !hasSingleLeadingSlash(u.Path) || strings.ContainsRune(u.Path, '\\') {
		return false
	}
	if strings.ContainsFunc(u.Path, isControlRune) || strings.ContainsFunc(u.Fragment, isControlRune) {
		return false
	}
	if hasTraversalSegment(u.Path) || isAuthLoopPath(u.Path) {
		return false
	}
	resolved, err := syntheticOrigin.Parse(raw)
	if err != nil {
		return false
	}
	return resolved.Scheme == syntheticOriginScheme && resolved.Host == syntheticOriginHost && resolved.User == nil
}

func formatSafeReturnTo(u *url.URL) string {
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
	if len(out) > MaxReturnToLength || strings.ContainsFunc(out, isUnsafeReturnToRune) {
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

func isAuthLoopPath(p string) bool {
	lower := strings.ToLower(p)
	for _, prefix := range [...]string{authPrefixLogin, authPrefixLogout, authPrefixSignupDone, authPrefixAuth} {
		if lower == prefix || strings.HasPrefix(lower, prefix+"/") {
			return true
		}
	}
	return false
}

func isControlRune(r rune) bool {
	return r <= 0x1f || r == 0x7f || unicode.IsControl(r)
}

func isUnsafeReturnToRune(r rune) bool {
	return r <= 0x20 || r == 0x7f || unicode.IsSpace(r) || unicode.IsControl(r)
}
