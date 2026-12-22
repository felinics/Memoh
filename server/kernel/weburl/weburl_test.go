package weburl_test

import (
	"net/url"
	"strings"
	"testing"
	"unicode"

	"github.com/felinics/memoh/v2/server/kernel/weburl"
)

func TestBuildPathAndAppendQuery(t *testing.T) {
	t.Parallel()

	if got := weburl.BuildPath("", nil); got != "/" {
		t.Fatalf("BuildPath empty = %q, want /", got)
	}
	if got := weburl.BuildPath("/items", url.Values{"b": {"2"}, "a": {"1"}, "empty": {"  "}}); got != "/items?a=1&b=2" {
		t.Fatalf("BuildPath = %q, want /items?a=1&b=2", got)
	}
	if got := weburl.AppendQuery("/items?mode=OLD#sec", url.Values{"mode": {"NEW"}, "return_to": {"/workspace/team"}}); got != "/items?mode=NEW&return_to=%2Fworkspace%2Fteam#sec" {
		t.Fatalf("AppendQuery = %q", got)
	}
	if got := weburl.AppendReturnTo("/target", "/workspace/profile?tab=general"); got != "/target?return_to=%2Fworkspace%2Fprofile%3Ftab%3Dgeneral" {
		t.Fatalf("AppendReturnTo = %q", got)
	}
	if got := weburl.AppendReturnTo("/target", "/"); got != "/target" {
		t.Fatalf("AppendReturnTo root = %q, want /target", got)
	}
	if got := weburl.AppendReturnTo("/target", "https://evil.example/x"); got != "/target" {
		t.Fatalf("AppendReturnTo malicious = %q, want /target", got)
	}
	if got := weburl.AppendReturnTo("/target", "/blocked/sub", "/blocked"); got != "/target" {
		t.Fatalf("AppendReturnTo blocked = %q, want /target", got)
	}
	if got := weburl.JoinUniqueNonEmpty([]string{" a ", "", "b", "a"}, ","); got != "a,b" {
		t.Fatalf("JoinUniqueNonEmpty = %q, want a,b", got)
	}

	if got := weburl.BuildPath("/target", weburl.CollectOptions(weburl.WithReturnTo("/workspace/team"), weburl.WithParam("mode", "OK"))); got != "/target?mode=OK&return_to=%2Fworkspace%2Fteam" {
		t.Fatalf("WithReturnTo valid = %q", got)
	}
	if got := weburl.BuildPath("/target", weburl.CollectOptions(weburl.WithReturnTo("https://evil.example/x"))); got != "/target" {
		t.Fatalf("WithReturnTo malicious = %q, want /target", got)
	}
	if got := weburl.BuildPath("/target", weburl.CollectOptions(weburl.WithReturnTo("/blocked/step", "/blocked"))); got != "/target" {
		t.Fatalf("WithReturnTo blocked = %q, want /target", got)
	}
}

func TestSanitizeRelativePath(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		in      string
		blocked []string
		want    string
	}{
		{"empty", "", nil, "/"},
		{"root", "/", nil, "/"},
		{"simple_path", "/workspace/profile", nil, "/workspace/profile"},
		{"path_with_query_and_fragment", "/workspace/profile?tab=general#section.a", nil, "/workspace/profile?tab=general#section.a"},
		{"trims_outer_spaces", " /workspace/team?modal=add ", nil, "/workspace/team?modal=add"},
		{"encoded_query_space", "/verify?code=ABCD%20EFGH", nil, "/verify?code=ABCD%20EFGH"},
		{"reject_scheme_https", "https://evil.example/path", nil, "/"},
		{"reject_scheme_javascript", "javascript:alert(1)", nil, "/"},
		{"reject_protocol_relative", "//evil.example/path", nil, "/"},
		{"reject_triple_slash", "///evil.example/path", nil, "/"},
		{"reject_slash_backslash", `/\evil.example/path`, nil, "/"},
		{"reject_interior_backslash", `/workspace\item`, nil, "/"},
		{"reject_encoded_slash_open_redirect", "/%2fevil.example", nil, "/"},
		{"reject_encoded_backslash", "/%5cevil.example", nil, "/"},
		{"reject_userinfo_authority", "//user@evil.example/path", nil, "/"},
		{"reject_traversal", "/workspace/../../etc/passwd", nil, "/"},
		{"reject_encoded_traversal", "/workspace/%2e%2e/secret", nil, "/"},
		{"reject_crlf", "/ok\r\nSet-Cookie: a=b", nil, "/"},
		{"reject_nul", "/ok\x00bad", nil, "/"},
		{"reject_del", "/ok\x7f", nil, "/"},
		{"reject_tab", "/ok\tpath", nil, "/"},
		{"reject_interior_space", "/workspace/profile ?tab=general", nil, "/"},
		{"reject_query_space", "/workspace/profile?tab=gen eral", nil, "/"},
		{"reject_encoded_control_in_path", "/ok%0abad", nil, "/"},
		{"reject_encoded_control_in_fragment", "/ok#sec%0abad", nil, "/"},
		{"reject_oversized", "/" + strings.Repeat("a", weburl.MaxRelativePathLength), nil, "/"},
		{"allow_path_when_no_blocked_prefixes", "/callback/step", nil, "/callback/step"},
		{"reject_blocked_exact", "/callback", []string{"/callback", "/flow/complete"}, "/"},
		{"reject_blocked_subtree", "/callback/step?x=1", []string{"/callback", "/flow/complete"}, "/"},
		{"reject_blocked_case_insensitive", "/CALLBACK?x=1", []string{"/callback"}, "/"},
		{"reject_blocked_nested_prefix", "/flow/complete?return_to=/", []string{"/flow/complete/"}, "/"},
		{"allow_blocked_prefix_sibling", "/callback-help", []string{"/callback"}, "/callback-help"},
		{"ignore_malformed_blocked_prefix", "/ok", []string{"", "relative", "//bad"}, "/ok"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := weburl.SanitizeRelativePath(tc.in, tc.blocked...)
			if got != tc.want {
				t.Fatalf("SanitizeRelativePath(%q, %v) = %q, want %q", tc.in, tc.blocked, got, tc.want)
			}
			if again := weburl.SanitizeRelativePath(got, tc.blocked...); again != got {
				t.Fatalf("SanitizeRelativePath not idempotent: %q -> %q -> %q", tc.in, got, again)
			}
		})
	}
}

func FuzzSanitizeRelativePath(f *testing.F) {
	for _, seed := range []string{
		"", "/", "/workspace/profile?tab=general#section.a",
		"//evil.example", `/\evil.example`, "https://evil.example/x",
		"/blocked", "/blocked/sub/path", "/%2fevil.example",
		"/foo/../bar", "/ok\r\nHeader: x", " /items?filter=unread ",
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		safe := weburl.SanitizeRelativePath(raw, "/blocked")
		if !strings.HasPrefix(safe, "/") || strings.HasPrefix(safe, "//") || strings.HasPrefix(safe, "/\\") {
			t.Fatalf("SanitizeRelativePath(%q) = %q violated leading-slash invariant", raw, safe)
		}
		if len(raw) > weburl.MaxRelativePathLength && safe != "/" {
			t.Fatalf("SanitizeRelativePath accepted oversized input (%d bytes)", len(raw))
		}
		if len(safe) > weburl.MaxRelativePathLength {
			t.Fatalf("SanitizeRelativePath(%q) expanded beyond max length: %d", raw, len(safe))
		}
		if strings.ContainsFunc(safe, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
			t.Fatalf("SanitizeRelativePath(%q) = %q contains whitespace or control rune", raw, safe)
		}
		parsed, err := url.Parse(safe)
		if err != nil {
			t.Fatalf("SanitizeRelativePath(%q) = %q failed url.Parse: %v", raw, safe, err)
		}
		if parsed.IsAbs() || parsed.Host != "" || parsed.User != nil {
			t.Fatalf("SanitizeRelativePath(%q) = %q is not relative: %+v", raw, safe, parsed)
		}
		if again := weburl.SanitizeRelativePath(safe, "/blocked"); again != safe {
			t.Fatalf("SanitizeRelativePath not idempotent: %q -> %q -> %q", raw, safe, again)
		}
	})
}
