package textkit_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/felinics/memoh/v2/server/kernel/textkit"
)

func referenceTruncateUTF8(s string, maxBytes int) string {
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

func TestTruncateUTF8(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in    string
		limit int
		want  string
	}{
		{"abc", 3, "abc"},
		{"abc", 2, "ab"},
		{"café", 5, "café"},
		{"café", 4, "caf"},
		{"世界", 6, "世界"},
		{"世界", 5, "世"},
		{"世界", 3, "世"},
		{"世界", 2, ""},
		{"東京", 6, "東京"},
		{"東京", 4, "東"},
		{"a😀b", 4, "a"},
		{"a😀b", 5, "a😀"},
		// Orphan continuation bytes must never drop preceding valid runes.
		{"abc\x80", 3, "abc"},
		{"世界\x80", 6, "世界"},
		{"東京\x80", 6, "東京"},
		{"café\x80", 5, "café"},
		{"😀\x80", 4, "😀"},
		{"a\xe4\xb8", 2, "a\xe4"},
		{strings.Repeat("\x80", 9), 8, strings.Repeat("\x80", 8)},
		{"abc", 0, ""},
		{"abc", -1, ""},
	} {
		if got := textkit.TruncateUTF8(tc.in, tc.limit); got != tc.want {
			t.Errorf("TruncateUTF8(%q, %d) = %q, want %q", tc.in, tc.limit, got, tc.want)
		}
	}
}

func FuzzTruncateUTF8(f *testing.F) {
	f.Add("report.txt", 4)
	f.Add(strings.Repeat("世界", 40), 100)
	f.Add("café😀東京", 5)
	f.Add("abc\x80", 3)
	f.Add("世界\x80", 6)
	f.Add("😀\x80", 4)
	f.Add("a\xe4\xb8", 2)
	f.Add("abc", -1)
	f.Fuzz(func(t *testing.T, s string, limit int) {
		got := textkit.TruncateUTF8(s, limit)
		if len(got) > max(limit, 0) || !strings.HasPrefix(s, got) {
			t.Fatalf("TruncateUTF8(%q, %d) = %q", s, limit, got)
		}
		if want := referenceTruncateUTF8(s, limit); got != want {
			t.Fatalf("TruncateUTF8(%q, %d) = %q, want reference %q", s, limit, got, want)
		}
		if !utf8.ValidString(s) {
			return
		}
		if !utf8.ValidString(got) {
			t.Fatalf("TruncateUTF8(%q, %d) = %q split a UTF-8 rune", s, limit, got)
		}
		// Nothing that still fits may be dropped.
		if rest := s[len(got):]; rest != "" && limit > 0 {
			if _, size := utf8.DecodeRuneInString(rest); len(got)+size <= limit {
				t.Fatalf("TruncateUTF8(%q, %d) = %q dropped a rune that fits", s, limit, got)
			}
		}
	})
}

func TestTruncateRunes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in    string
		limit int
		want  string
	}{
		{"世界ab", 3, "世界a"},
		{"東京", 2, "東京"},
		{"東京", 9, "東京"},
		{"café", 4, "café"},
		{"café", 3, "caf"},
		{"a😀b", 2, "a😀"},
		// Invalid bytes each count as one rune and are preserved verbatim.
		{"\xff\xff\xff", 2, "\xff\xff"},
		{"", 3, ""},
		{"abc", 0, ""},
		{"abc", -1, ""},
	} {
		if got := textkit.TruncateRunes(tc.in, tc.limit); got != tc.want {
			t.Errorf("TruncateRunes(%q, %d) = %q, want %q", tc.in, tc.limit, got, tc.want)
		}
	}
}

func TestCleanUTF8(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"東京 ok":            "東京 ok",
		"café":             "café",
		"a\x00b":           "ab",
		"世\xe5\x8f界":       "世界",
		"\xe5\x00\x8f\x91": "",
		"\x00\xff":         "",
	} {
		if got := textkit.CleanUTF8(in); got != want {
			t.Errorf("CleanUTF8(%q) = %q, want %q", in, got, want)
		}
	}
}

// FuzzTextHelpersCompose checks that callers can combine the helpers and keep every guarantee.
func FuzzTextHelpersCompose(f *testing.F) {
	f.Add("世界\x00\xff😀.txt", 7, 3)
	f.Add("\xe5\x00\x8f\x91", 6, 2)
	f.Add("café\x00東京", 6, 4)
	f.Add("abc", 0, -1)
	f.Fuzz(func(t *testing.T, s string, maxBytes, maxRunes int) {
		clean := textkit.CleanUTF8(s)
		if !utf8.ValidString(clean) || strings.ContainsRune(clean, 0) {
			t.Fatalf("CleanUTF8(%q) = %q is not storable", s, clean)
		}
		got := textkit.TruncateUTF8(textkit.TruncateRunes(clean, maxRunes), maxBytes)
		if other := textkit.TruncateRunes(textkit.TruncateUTF8(clean, maxBytes), maxRunes); got != other {
			t.Fatalf("order changed the result: %q and %q", got, other)
		}
		if !utf8.ValidString(got) || !strings.HasPrefix(clean, got) ||
			len(got) > max(maxBytes, 0) || utf8.RuneCountInString(got) > max(maxRunes, 0) {
			t.Fatalf("combined cut of %q to %d bytes and %d runes = %q", clean, maxBytes, maxRunes, got)
		}
	})
}
