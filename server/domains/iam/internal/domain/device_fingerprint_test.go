package domain_test

import (
	"testing"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

func TestDeviceFingerprint(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		ua   string
		want string
	}{
		{
			name: "chrome_on_macos",
			ua:   "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36",
			want: "Chrome on macOS",
		},
		{
			name: "chrome_version_upgrade_stable_fingerprint",
			ua:   "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36",
			want: "Chrome on macOS",
		},
		{
			name: "edge_on_windows_truncated_120",
			ua:   authctx.SummarizeUserAgent("Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36 Edg/126.0.0.0"),
			want: "Edge on Windows",
		},
		{
			name: "safari_on_ios_truncated_120",
			ua:   authctx.SummarizeUserAgent("Mozilla/5.0 (iPhone; CPU iPhone OS 17_5 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.5 Mobile/15E148 Safari/604.1"),
			want: "Safari on iOS",
		},
		{
			name: "firefox_on_linux",
			ua:   "Mozilla/5.0 (X11; Linux x86_64; rv:128.0) Gecko/20100101 Firefox/128.0",
			want: "Firefox on Linux",
		},
		{
			name: "chrome_on_android",
			ua:   "Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Mobile Safari/537.36",
			want: "Chrome on Android",
		},
		{
			name: "opera_on_windows",
			ua:   "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/125.0.0.0 Safari/537.36 OPR/111.0.0.0",
			want: "Opera on Windows",
		},
		{
			name: "chrome_on_chromeos",
			ua:   "Mozilla/5.0 (X11; CrOS x86_64 14541.0.0) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36",
			want: "Chrome on ChromeOS",
		},
		{
			name: "cli_fallback",
			ua:   "curl/8.7.1",
			want: "curl/8.7.1",
		},
		{
			name: "empty_unknown",
			ua:   "   ",
			want: "Unknown device",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := domain.DeviceFingerprint(tc.ua); got != tc.want {
				t.Fatalf("DeviceFingerprint(%q) = %q, want %q", tc.ua, got, tc.want)
			}
		})
	}
}
