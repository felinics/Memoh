package clikit_test

import (
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/clikit"
)

func TestParseWorkspaceOriginValid(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"http://localhost:18080":         "http://localhost:18080",
		"http://127.0.0.1:18080":         "http://127.0.0.1:18080",
		"http://[::1]:18080":             "http://[::1]:18080",
		"http://LOCALHOST:80/":           "http://localhost",
		"https://memoh.example.com":      "https://memoh.example.com",
		"HTTPS://MEMOH.EXAMPLE.COM:443/": "https://memoh.example.com",
		"https://app.example.com:8443/":  "https://app.example.com:8443",
		"https://127.0.0.1:8443/":        "https://127.0.0.1:8443",
		"https://localhost:9443":         "https://localhost:9443",
		"https://[::1]:8443":             "https://[::1]:8443",
		"https://[::1]:443/":             "https://[::1]",
		"https://[2001:0DB8::1]":         "https://[2001:db8::1]",
		"http://localhost:3029":          "http://localhost:3029",
		"HTTP://LOCALHOST:80/":           "http://localhost",
		"http://127.0.0.1:18080/":        "http://127.0.0.1:18080",
		"http://192.168.1.50:18080":      "http://192.168.1.50:18080",
		"http://memoh.example.com":       "http://memoh.example.com",
		"http://memoh.example.com:80/":   "http://memoh.example.com",
	}
	for raw, want := range cases {
		t.Run(raw, func(t *testing.T) {
			t.Parallel()
			got, err := clikit.ParseWorkspaceOrigin(raw)
			if err != nil || got != want {
				t.Fatalf("ParseWorkspaceOrigin(%q) = (%q, %v), want (%q, nil)", raw, got, err, want)
			}
		})
	}
}

func TestParseWorkspaceOriginRejectsUnsafeInputs(t *testing.T) {
	t.Parallel()

	cases := []string{
		"",
		"   ",
		" https://memoh.example.com",
		"https://memoh.example.com ",
		"ws://memoh.example.com",
		"ftp://memoh.example.com",
		"javascript:alert(1)",
		"https:memoh.example.com",
		"https://",
		"https:///memoh.example.com",
		"https://:443",
		"https://user@memoh.example.com",
		"https://user:s3cret_pass@memoh.example.com",
		"https://memoh.example.com/api",
		"https://memoh.example.com//",
		"https://memoh.example.com/%2f",
		"https://memoh.example.com?team=1",
		"https://memoh.example.com?",
		"https://memoh.example.com#frag",
		"https://memoh.example.com:",
		"https://memoh.example.com:0",
		"https://memoh.example.com:0443",
		"https://memoh.example.com:65536",
		"https://memoh.example.com:abc",
		"https://memoh.example.com::443",
		"https://memoh.example.com:+443",
		"https://0.0.0.0:443",
		"https://[::]:443",
		"https://[::ffff:0.0.0.0]",
		"https://[::ffff:0:0]",
		"https://[::FFFF:0.0.0.0]:8443",
		"https://[0:0:0:0:0:ffff:0:0]:443",
		"https://[fe80::1%25en0]",
		"https://[127.0.0.1]",
		"https://[::1]extra",
		"https://[2001:db8::1][2]",
		"https://[::1]:",
		"https://127.1",
		"https://0127.0.0.1",
		"https://999.999.999.999",
		"https://2130706433",
		"https://.example.com",
		"https://example.com.",
		"https://a..b.example.com",
		"https://-bad.example.com",
		"https://bad-.example.com",
		"https://a[1].example.com",
		"https://exämple.com",
		"https://example.com;id",
		"https://example.com&&id",
		"https://example.com|id",
		"https://example.com$(id)",
		"https://example.com`id`",
		"https://example.com\nid",
		"https://example.com\rid",
		"https://example.com'x",
		`https://example.com"x`,
		`https://example.com\x`,
		"https://example.com\x00x",
		"https://" + strings.Repeat("a", 254) + ".example.com",
		"https://" + strings.Repeat("a", 64) + ".example.com",
		"https://" + strings.Repeat("a", 2048),
	}
	for _, raw := range cases {
		t.Run(raw, func(t *testing.T) {
			t.Parallel()
			got, err := clikit.ParseWorkspaceOrigin(raw)
			if err == nil {
				t.Fatalf("ParseWorkspaceOrigin(%q) = %q, want error", raw, got)
			}
			if clikit.ExitCode(err) != clikit.ExitUsage {
				t.Fatalf("ExitCode(%q) = %d, want %d", raw, clikit.ExitCode(err), clikit.ExitUsage)
			}
			if strings.Contains(err.Error(), "s3cret_pass") {
				t.Fatalf("error leaked credential: %v", err)
			}
			if raw != "" && len(raw) > 4 && strings.Contains(err.Error(), raw) {
				t.Fatalf("error echoed raw input %q: %v", raw, err)
			}
		})
	}
}

func TestParseWorkspaceTeam(t *testing.T) {
	t.Parallel()

	const valid = "tnt_01maymp0zrfcdbnwsrr5wzbnr3"
	got, err := clikit.ParseWorkspaceTeam(valid)
	if err != nil || got != valid {
		t.Fatalf("ParseWorkspaceTeam(%q) = (%q, %v), want (%q, nil)", valid, got, err, valid)
	}

	validSuffix := strings.TrimPrefix(valid, "tnt_")
	bad := []string{
		"",
		"   ",
		"acme",
		"tnt_1",
		" " + valid,
		valid + " ",
		"usr_" + validSuffix,
		"wks_" + validSuffix,
		"tnt_00000000000000000000000000",
		"tnt_80000000000000000000000000",
		"tnt_" + strings.ToUpper(validSuffix),
		"tnt_" + validSuffix[:25] + "i",
		"tnt_" + validSuffix[:25],
		valid + "x",
		valid + ";id",
		valid + "\x00",
		"s3cret_team_token",
	}
	for _, raw := range bad {
		t.Run(raw, func(t *testing.T) {
			t.Parallel()
			got, err := clikit.ParseWorkspaceTeam(raw)
			if err == nil {
				t.Fatalf("ParseWorkspaceTeam(%q) = %q, want error", raw, got)
			}
			if clikit.ExitCode(err) != clikit.ExitUsage {
				t.Fatalf("ExitCode(%q) = %d, want %d", raw, clikit.ExitCode(err), clikit.ExitUsage)
			}
			if strings.Contains(err.Error(), "s3cret_team_token") {
				t.Fatalf("error leaked secret: %v", err)
			}
			if raw != "" && len(raw) > 4 && strings.Contains(err.Error(), raw) {
				t.Fatalf("error echoed raw input %q: %v", raw, err)
			}
		})
	}
}
