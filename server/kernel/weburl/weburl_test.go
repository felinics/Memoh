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
	if got := weburl.AppendQuery("/login?outcome=OLD#sec", url.Values{"outcome": {"NEW"}, "return_to": {"/settings/team"}}); got != "/login?outcome=NEW&return_to=%2Fsettings%2Fteam#sec" {
		t.Fatalf("AppendQuery = %q", got)
	}
	if got := weburl.AppendReturnTo("/login", "/settings/account?tab=security"); got != "/login?return_to=%2Fsettings%2Faccount%3Ftab%3Dsecurity" {
		t.Fatalf("AppendReturnTo = %q", got)
	}
	if got := weburl.AppendReturnTo("/login", "/"); got != "/login" {
		t.Fatalf("AppendReturnTo root = %q, want /login", got)
	}
	if got := weburl.AppendReturnTo("/login", "https://evil.example/x"); got != "/login" {
		t.Fatalf("AppendReturnTo malicious = %q, want /login", got)
	}
	if got := weburl.JoinUniqueNonEmpty([]string{" a ", "", "b", "a"}, ","); got != "a,b" {
		t.Fatalf("JoinUniqueNonEmpty = %q, want a,b", got)
	}

	if got := weburl.BuildPath("/login", weburl.CollectOptions(weburl.WithReturnTo("/settings/team"), weburl.WithParam("outcome", "OK"))); got != "/login?outcome=OK&return_to=%2Fsettings%2Fteam" {
		t.Fatalf("WithReturnTo valid = %q", got)
	}
	if got := weburl.BuildPath("/login", weburl.CollectOptions(weburl.WithReturnTo("https://evil.example/x"))); got != "/login" {
		t.Fatalf("WithReturnTo malicious = %q, want /login", got)
	}
}

func TestSanitizeReturnTo(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
		want string
	}{
		{"empty", "", "/"},
		{"root", "/", "/"},
		{"simple_path", "/settings/account", "/settings/account"},
		{"path_with_query_and_fragment", "/settings/account?tab=security#account.security.mfa", "/settings/account?tab=security#account.security.mfa"},
		{"trims_outer_spaces", " /settings/team?modal=invite ", "/settings/team?modal=invite"},
		{"encoded_query_space", "/device?user_code=ABCD%20EFGH", "/device?user_code=ABCD%20EFGH"},
		{"reject_scheme_https", "https://evil.example/path", "/"},
		{"reject_scheme_javascript", "javascript:alert(1)", "/"},
		{"reject_protocol_relative", "//evil.example/path", "/"},
		{"reject_triple_slash", "///evil.example/path", "/"},
		{"reject_slash_backslash", `/\evil.example/path`, "/"},
		{"reject_interior_backslash", `/settings\tenant`, "/"},
		{"reject_encoded_slash_open_redirect", "/%2fevil.example", "/"},
		{"reject_encoded_backslash", "/%5cevil.example", "/"},
		{"reject_userinfo_authority", "//user@evil.example/path", "/"},
		{"reject_traversal", "/settings/../../etc/passwd", "/"},
		{"reject_encoded_traversal", "/settings/%2e%2e/secret", "/"},
		{"reject_crlf", "/ok\r\nSet-Cookie: a=b", "/"},
		{"reject_nul", "/ok\x00bad", "/"},
		{"reject_del", "/ok\x7f", "/"},
		{"reject_tab", "/ok\tpath", "/"},
		{"reject_interior_space", "/settings/account ?tab=security", "/"},
		{"reject_query_space", "/settings/account?tab=sec urity", "/"},
		{"reject_encoded_control_in_path", "/ok%0abad", "/"},
		{"reject_encoded_control_in_fragment", "/ok#sec%0abad", "/"},
		{"reject_oversized", "/" + strings.Repeat("a", weburl.MaxReturnToLength), "/"},
		{"reject_auth_loop_login", "/login", "/"},
		{"reject_auth_loop_login_mfa", "/login/mfa?methods=totp", "/"},
		{"reject_auth_loop_login_uppercase", "/LOGIN?outcome=X", "/"},
		{"reject_auth_loop_logout", "/logout", "/"},
		{"reject_auth_loop_signup_complete", "/signup/complete?return_to=/", "/"},
		{"reject_auth_loop_auth_prefix", "/auth/v1/oauth/google/start", "/"},
		{"allow_non_loop_prefix_sibling", "/login-help", "/login-help"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := weburl.SanitizeReturnTo(tc.in)
			if got != tc.want {
				t.Fatalf("SanitizeReturnTo(%q) = %q, want %q", tc.in, got, tc.want)
			}
			if again := weburl.SanitizeReturnTo(got); again != got {
				t.Fatalf("SanitizeReturnTo not idempotent: %q -> %q -> %q", tc.in, got, again)
			}
		})
	}
}

func FuzzSanitizeReturnTo(f *testing.F) {
	for _, seed := range []string{
		"", "/", "/settings/account?tab=security#account.security.mfa",
		"//evil.example", `/\evil.example`, "https://evil.example/x",
		"/login", "/auth/v1/oauth/google/start", "/%2fevil.example",
		"/foo/../bar", "/ok\r\nHeader: x", " /notifications?filter=unread ",
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		safe := weburl.SanitizeReturnTo(raw)
		if !strings.HasPrefix(safe, "/") || strings.HasPrefix(safe, "//") || strings.HasPrefix(safe, "/\\") {
			t.Fatalf("SanitizeReturnTo(%q) = %q violated leading-slash invariant", raw, safe)
		}
		if len(raw) > weburl.MaxReturnToLength && safe != "/" {
			t.Fatalf("SanitizeReturnTo accepted oversized input (%d bytes)", len(raw))
		}
		if len(safe) > weburl.MaxReturnToLength {
			t.Fatalf("SanitizeReturnTo(%q) expanded beyond max length: %d", raw, len(safe))
		}
		if strings.ContainsFunc(safe, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
			t.Fatalf("SanitizeReturnTo(%q) = %q contains whitespace or control rune", raw, safe)
		}
		parsed, err := url.Parse(safe)
		if err != nil {
			t.Fatalf("SanitizeReturnTo(%q) = %q failed url.Parse: %v", raw, safe, err)
		}
		if parsed.IsAbs() || parsed.Host != "" || parsed.User != nil {
			t.Fatalf("SanitizeReturnTo(%q) = %q is not relative: %+v", raw, safe, parsed)
		}
		if again := weburl.SanitizeReturnTo(safe); again != safe {
			t.Fatalf("SanitizeReturnTo not idempotent: %q -> %q -> %q", raw, safe, again)
		}
	})
}
