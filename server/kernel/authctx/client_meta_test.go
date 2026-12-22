package authctx_test

import (
	"context"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

func TestClientMetaContextRoundTrip(t *testing.T) {
	t.Parallel()

	var nilCtx context.Context
	if got := authctx.ClientMetaFromContext(nilCtx); got != (authctx.ClientMeta{}) {
		t.Fatalf("ClientMetaFromContext(nil) = %+v, want zero", got)
	}
	if got := authctx.ClientMetaFromContext(t.Context()); got != (authctx.ClientMeta{}) {
		t.Fatalf("ClientMetaFromContext(empty) = %+v, want zero", got)
	}

	want := authctx.ClientMeta{
		ClientIP:  "198.51.100.42",
		UserAgent: "Mozilla/5.0",
	}
	ctx := authctx.WithClientMeta(t.Context(), want)
	if got := authctx.ClientMetaFromContext(ctx); got != want {
		t.Fatalf("ClientMetaFromContext() = %+v, want %+v", got, want)
	}
}

func TestMaskIP(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "ipv4", in: "198.51.100.42", want: "198.51.100.0/24"},
		{name: "ipv4_trimmed", in: "  203.0.113.99 \t", want: "203.0.113.0/24"},
		{name: "ipv4_loopback", in: "127.0.0.1", want: "127.0.0.0/24"},
		{name: "ipv4_mapped_ipv6", in: "::ffff:198.51.100.42", want: "198.51.100.0/24"},
		{name: "ipv4_mapped_ipv6_with_zone", in: "::ffff:198.51.100.42%eth0", want: "198.51.100.0/24"},
		{name: "ipv6", in: "2001:db8:abcd:1234::5678", want: "2001:db8:abcd::/48"},
		{name: "ipv6_with_zone", in: "fe80::1%eth0", want: "fe80::/48"},
		{name: "ipv6_loopback", in: "::1", want: "::/48"},
		{name: "empty", in: "", want: ""},
		{name: "whitespace", in: "   ", want: ""},
		{name: "invalid", in: "not-an-ip", want: ""},
		{name: "with_port", in: "198.51.100.42:8080", want: ""},
		{name: "already_masked_cidr", in: "198.51.100.0/24", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := authctx.MaskIP(tc.in); got != tc.want {
				t.Fatalf("MaskIP(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestSummarizeUserAgent(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "empty", in: "", want: ""},
		{name: "plain_ascii", in: "curl/8.7.1", want: "curl/8.7.1"},
		{name: "strips_c0_del_and_c1_controls", in: "Agent\x00/1.0\r\n\t\x7f\u0085(Test)", want: "Agent/1.0(Test)"},
		{name: "exact_120_ascii", in: strings.Repeat("a", 120), want: strings.Repeat("a", 120)},
		{name: "over_120_ascii", in: strings.Repeat("a", 150), want: strings.Repeat("a", 120)},
		{
			name: "c1_control_at_byte_119_skipped_before_bound_check",
			in:   strings.Repeat("a", 119) + "\u0085" + "Z",
			want: strings.Repeat("a", 119) + "Z",
		},
		{
			name: "multibyte_3byte_rune_at_byte_119_does_not_overflow_or_split",
			in:   strings.Repeat("a", 119) + "中" + "x",
			want: strings.Repeat("a", 119),
		},
		{
			name: "multibyte_2byte_rune_fits_exactly_at_120",
			in:   strings.Repeat("a", 118) + "é" + "x",
			want: strings.Repeat("a", 118) + "é",
		},
		{
			name: "multibyte_4byte_emoji_boundary",
			in:   strings.Repeat("a", 117) + "🚀" + "b",
			want: strings.Repeat("a", 117),
		},
		{
			name: "all_cjk_exact_40_runes_120_bytes",
			in:   strings.Repeat("中", 45),
			want: strings.Repeat("中", 40),
		},
		{
			name: "malformed_utf8_mid_string",
			in:   "Agent\xff/1.0",
			want: "Agent\ufffd/1.0",
		},
		{
			name: "malformed_utf8_at_byte_119_does_not_overflow_120",
			in:   strings.Repeat("a", 119) + "\xff" + "x",
			want: strings.Repeat("a", 119),
		},
		{
			name: "malformed_utf8_at_byte_117_fits_120",
			in:   strings.Repeat("a", 117) + "\xff" + "x",
			want: strings.Repeat("a", 117) + "\ufffd",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := authctx.SummarizeUserAgent(tc.in)
			if got != tc.want {
				t.Fatalf("SummarizeUserAgent(%q) = %q (len=%d), want %q (len=%d)", tc.in, got, len(got), tc.want, len(tc.want))
			}
			if len(got) > 120 {
				t.Fatalf("SummarizeUserAgent exceeded 120 bytes: len=%d", len(got))
			}
			if !utf8.ValidString(got) {
				t.Fatalf("SummarizeUserAgent produced invalid UTF-8: %x", got)
			}
			if strings.ContainsFunc(got, unicode.IsControl) {
				t.Fatalf("SummarizeUserAgent retained control rune: %q", got)
			}
		})
	}
}
