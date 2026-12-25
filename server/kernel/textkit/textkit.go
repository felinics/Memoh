// Package textkit provides shared UTF-8 text helpers. Each function does one thing; callers combine them, for example
// TruncateUTF8(CleanUTF8(s), limit), and keep their own limits and fallbacks.
package textkit

import (
	"strings"
	"unicode/utf8"
)

// TruncateUTF8 returns the longest prefix of s that fits in maxBytes bytes without splitting a UTF-8 rune
// (it operates on Unicode code points, not grapheme clusters). On invalid UTF-8 input it matches Go's
// string range boundaries, keeping valid runes intact before stray continuation bytes. A non-positive
// maxBytes yields an empty string.
func TruncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	for back := range min(utf8.UTFMax, maxBytes+1) {
		idx := maxBytes - back
		if utf8.RuneStart(s[idx]) {
			if back == 0 {
				return s[:maxBytes]
			}
			_, size := utf8.DecodeRuneInString(s[idx:])
			if idx+size > maxBytes {
				return s[:idx]
			}
			return s[:maxBytes]
		}
	}
	return s[:maxBytes]
}

// TruncateRunes returns the prefix of s containing at most maxRunes UTF-8 runes (it counts Unicode code
// points, not grapheme clusters). Following Go's string range semantics, each invalid UTF-8 byte counts
// as one rune and is preserved verbatim; callers that require valid UTF-8 should combine this with
// CleanUTF8. A non-positive maxRunes yields an empty string.
func TruncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

// CleanUTF8 strips invalid UTF-8 byte sequences and NUL bytes, neither of which PostgreSQL accepts in
// text columns. Invalid UTF-8 sequences are removed before NUL bytes so malformed fragments separated by
// NUL cannot merge into a valid rune.
func CleanUTF8(s string) string {
	return strings.ReplaceAll(strings.ToValidUTF8(s, ""), "\x00", "")
}
