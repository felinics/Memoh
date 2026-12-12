package i18n_test

import (
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/i18n"
)

func TestFormatMoney(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		locale   string
		minor    int64
		currency string
		want     string
	}{
		{name: "en_usd", locale: "en-US", minor: 1200, currency: "USD", want: "$12.00"},
		{name: "en_usd_thousands", locale: "en-US", minor: 150050, currency: "USD", want: "$1,500.50"},
		{name: "en_usd_negative", locale: "en-US", minor: -1200, currency: "USD", want: "-$12.00"},
		{name: "en_cny", locale: "en-US", minor: 8800, currency: "CNY", want: "CN¥88.00"},
		{name: "zh_cn_cny", locale: "zh-CN", minor: 8800, currency: "CNY", want: "￥88.00"},
		{name: "en_jpy_zero_decimal", locale: "en-US", minor: 1200, currency: "JPY", want: "¥1,200"},
		{name: "ja_jpy_zero_decimal", locale: "ja-JP", minor: 150000, currency: "JPY", want: "￥150,000"},
		{name: "en_krw_zero_decimal", locale: "en-US", minor: 5000, currency: "KRW", want: "₩5,000"},
		{name: "zh_hk_hkd", locale: "zh-HK", minor: 9900, currency: "HKD", want: "HK$99.00"},
		{name: "en_eur", locale: "en-US", minor: 4250, currency: "EUR", want: "€42.50"},
		{name: "en_huf_two_decimal", locale: "en-US", minor: 10000, currency: "HUF", want: "HUF100.00"},
		{name: "en_bif_zero_decimal", locale: "en-US", minor: 5000, currency: "BIF", want: "BIF5,000"},
		{name: "en_pyg_zero_decimal", locale: "en-US", minor: 7500, currency: "PYG", want: "PYG7,500"},
		{name: "en_kwd_three_decimal", locale: "en-US", minor: 12345, currency: "KWD", want: "KWD12.345"},
		{name: "unknown_currency_fallback", locale: "en-US", minor: 1250, currency: "ZZZ", want: "12.50 ZZZ"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := i18n.FormatMoney(tc.locale, tc.minor, tc.currency)
			if got != tc.want {
				t.Fatalf("FormatMoney(%q, %d, %q) = %q, want %q", tc.locale, tc.minor, tc.currency, got, tc.want)
			}
		})
	}
}

func TestFormatDateAndDateTime(t *testing.T) {
	t.Parallel()

	ts := time.Date(2026, time.December, 3, 4, 24, 42, 0, time.UTC)

	dateCases := []struct {
		locale string
		tz     string
		want   string
	}{
		{locale: "en-US", tz: "UTC", want: "Dec 3, 2026"},
		{locale: "en-US", tz: "America/Los_Angeles", want: "Dec 2, 2026"},
		{locale: "zh-CN", tz: "Asia/Shanghai", want: "2026年12月3日"},
		{locale: "zh-HK", tz: "Asia/Hong_Kong", want: "2026年12月3日"},
		{locale: "ja-JP", tz: "Asia/Tokyo", want: "2026年12月3日"},
	}

	for _, tc := range dateCases {
		got := i18n.FormatDate(tc.locale, ts, tc.tz)
		if got != tc.want {
			t.Fatalf("FormatDate(%q, %q) = %q, want %q", tc.locale, tc.tz, got, tc.want)
		}
	}

	dtCases := []struct {
		locale string
		tz     string
		want   string
	}{
		{locale: "en-US", tz: "UTC", want: "Dec 3, 2026 at 4:24 AM (UTC)"},
		{locale: "en-US", tz: "America/New_York", want: "Dec 2, 2026 at 11:24 PM (UTC-5)"},
		{locale: "en-US", tz: "Asia/Kolkata", want: "Dec 3, 2026 at 9:54 AM (UTC+5:30)"},
		{locale: "zh-CN", tz: "Asia/Shanghai", want: "2026年12月3日 12:24（UTC+8）"},
		{locale: "zh-HK", tz: "Asia/Hong_Kong", want: "2026年12月3日 12:24（UTC+8）"},
		{locale: "ja-JP", tz: "Asia/Tokyo", want: "2026年12月3日 13:24（UTC+9）"},
		{locale: "zh-CN", tz: "Invalid/Zone", want: "2026年12月3日 04:24（UTC）"},
	}

	for _, tc := range dtCases {
		got := i18n.FormatDateTime(tc.locale, ts, tc.tz)
		if got != tc.want {
			t.Fatalf("FormatDateTime(%q, %q) = %q, want %q", tc.locale, tc.tz, got, tc.want)
		}
	}
}

func TestFormatNumber(t *testing.T) {
	t.Parallel()

	if got := i18n.FormatNumber("en-US", 1234567); got != "1,234,567" {
		t.Fatalf("FormatNumber(en-US, 1234567) = %q, want 1,234,567", got)
	}
	if got := i18n.FormatNumber("zh-CN", 98765); got != "98,765" {
		t.Fatalf("FormatNumber(zh-CN, 98765) = %q, want 98,765", got)
	}
	if got := i18n.FormatNumber("ja-JP", -42000); got != "-42,000" {
		t.Fatalf("FormatNumber(ja-JP, -42000) = %q, want -42,000", got)
	}
	if got := i18n.FormatNumber("de-DE", 1234567); !strings.Contains(got, "1.234.567") {
		t.Fatalf("FormatNumber(de-DE, 1234567) = %q, want 1.234.567", got)
	}
}
