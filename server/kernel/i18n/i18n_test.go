package i18n_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/i18n"
)

func TestConfigValidate(t *testing.T) {
	t.Parallel()

	if err := i18n.DefaultConfig().Validate(); err != nil {
		t.Fatalf("DefaultConfig().Validate() failed: %v", err)
	}

	badCases := []struct {
		name string
		cfg  i18n.Config
	}{
		{
			name: "empty_default",
			cfg:  i18n.Config{DefaultLocale: "", SupportedLocales: []string{"en-US"}},
		},
		{
			name: "invalid_default_tag",
			cfg:  i18n.Config{DefaultLocale: "invalid_tag!!!", SupportedLocales: []string{"en-US"}},
		},
		{
			name: "empty_supported",
			cfg:  i18n.Config{DefaultLocale: "en-US", SupportedLocales: nil},
		},
		{
			name: "duplicate_case_insensitive",
			cfg:  i18n.Config{DefaultLocale: "en-US", SupportedLocales: []string{"en-US", "en-us"}},
		},
		{
			name: "missing_default_in_supported",
			cfg:  i18n.Config{DefaultLocale: "en-US", SupportedLocales: []string{"zh-CN"}},
		},
		{
			name: "invalid_supported_tag",
			cfg:  i18n.Config{DefaultLocale: "en-US", SupportedLocales: []string{"en-US", "bad_locale!!"}},
		},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := tc.cfg.Validate(); err == nil {
				t.Fatalf("expected Config.Validate() error for %s", tc.name)
			}
		})
	}
}

func TestMatcherMatchTagAndValidateSupported(t *testing.T) {
	t.Parallel()

	m := i18n.DefaultMatcher()

	if got := m.DefaultLocale(); got != i18n.LocaleEnUS {
		t.Fatalf("DefaultLocale() = %q, want %q", got, i18n.LocaleEnUS)
	}
	sup := m.SupportedLocales()
	if !slices.Equal(sup, []string{i18n.LocaleEnUS, i18n.LocaleZhCN, i18n.LocaleZhHK, i18n.LocaleJaJP}) {
		t.Fatalf("SupportedLocales() = %v", sup)
	}
	sup[0] = "mutated"
	if m.SupportedLocales()[0] != i18n.LocaleEnUS {
		t.Fatal("SupportedLocales() did not return a defensive copy")
	}

	for _, raw := range []string{"zh", "zh-CN", "zh-Hans", " zh_cn "} {
		got, ok := m.MatchTag(raw)
		if !ok || got != i18n.LocaleZhCN {
			t.Fatalf("MatchTag(%q) = (%q, %v), want (%q, true)", raw, got, ok, i18n.LocaleZhCN)
		}
	}

	for _, raw := range []string{"zh-HK", "zh-TW", "zh-Hant", " zh_hk "} {
		got, ok := m.MatchTag(raw)
		if !ok || got != i18n.LocaleZhHK {
			t.Fatalf("MatchTag(%q) = (%q, %v), want (%q, true)", raw, got, ok, i18n.LocaleZhHK)
		}
	}

	for _, raw := range []string{"ja", "ja-JP", " ja_jp "} {
		got, ok := m.MatchTag(raw)
		if !ok || got != i18n.LocaleJaJP {
			t.Fatalf("MatchTag(%q) = (%q, %v), want (%q, true)", raw, got, ok, i18n.LocaleJaJP)
		}
	}

	for _, raw := range []string{"en", "en-US", "en-GB", "en-au"} {
		got, ok := m.MatchTag(raw)
		if !ok || got != i18n.LocaleEnUS {
			t.Fatalf("MatchTag(%q) = (%q, %v), want (%q, true)", raw, got, ok, i18n.LocaleEnUS)
		}
	}

	for _, raw := range []string{"", "   ", "fr-FR", "ko-KR", "invalid_tag!!!"} {
		if got, ok := m.MatchTag(raw); ok || got != "" {
			t.Fatalf("MatchTag(%q) = (%q, %v), want (\"\", false)", raw, got, ok)
		}
		_, err := m.ValidateSupported(raw)
		appErr, ok := errors.AsType[*apperr.Error](err)
		if !ok || appErr.Kind != apperr.KindInvalidInput || appErr.Code != "i18n.unsupported_locale" {
			t.Fatalf("ValidateSupported(%q) error = %v, want KindInvalidInput/i18n.unsupported_locale", raw, err)
		}
		wantVCode := apperr.ViolationNotAllowed
		if raw == "" || raw == "   " {
			wantVCode = apperr.ViolationRequired
		}
		_ = apperrtest.RequireViolation(t, err, "locale", wantVCode)
	}

	if got := m.Normalize("fr-FR"); got != i18n.LocaleEnUS {
		t.Fatalf("Normalize(fr-FR) = %q, want %q", got, i18n.LocaleEnUS)
	}
}

func TestMatcherAcceptLanguageAndFallbackOrder(t *testing.T) {
	t.Parallel()

	m := i18n.DefaultMatcher()

	cases := []struct {
		header string
		want   string
		ok     bool
	}{
		{header: "zh-TW,zh;q=0.9,en;q=0.8", want: i18n.LocaleZhHK, ok: true},
		{header: "ja-JP,en;q=0.8", want: i18n.LocaleJaJP, ok: true},
		{header: "fr-FR,en-GB;q=0.8,zh-CN;q=0.6", want: i18n.LocaleEnUS, ok: true},
		{header: "fr-FR,de-DE;q=0.9", want: "", ok: false},
		{header: "", want: "", ok: false},
		{header: ";;invalid;;", want: "", ok: false},
	}

	for _, tc := range cases {
		got, ok := m.MatchAcceptLanguage(tc.header)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("MatchAcceptLanguage(%q) = (%q, %v), want (%q, %v)", tc.header, got, ok, tc.want, tc.ok)
		}
	}

	// Custom default_locale = zh-CN placed first guarantees RFC 4647 fallback to zh-CN.
	zhDefault, err := i18n.NewMatcher(i18n.Config{
		DefaultLocale:    i18n.LocaleZhCN,
		SupportedLocales: []string{i18n.LocaleEnUS, i18n.LocaleZhCN},
	})
	if err != nil {
		t.Fatalf("NewMatcher: %v", err)
	}
	if got := zhDefault.Normalize("fr-FR"); got != i18n.LocaleZhCN {
		t.Fatalf("Normalize(fr-FR) with zh-CN default = %q, want %q", got, i18n.LocaleZhCN)
	}
	if got := zhDefault.ResolveForAnonymousRequest(t.Context(), "", "fr-FR"); got != i18n.LocaleZhCN {
		t.Fatalf("ResolveForAnonymousRequest with zh-CN default = %q, want %q", got, i18n.LocaleZhCN)
	}
}

func TestMatcherWaterfallResolution(t *testing.T) {
	t.Parallel()

	m := i18n.DefaultMatcher()
	ctxZh := i18n.WithLocale(t.Context(), i18n.LocaleZhCN)

	// Explicit wins over user, ctx, header, default.
	if got := m.ResolveForUserRequest(ctxZh, "en-GB", "zh-CN", "zh-TW"); got != i18n.LocaleEnUS {
		t.Fatalf("explicit override = %q, want en-US", got)
	}
	// User wins over ctx, header, default.
	if got := m.ResolveForUserRequest(ctxZh, "", "en-US", "zh-TW"); got != i18n.LocaleEnUS {
		t.Fatalf("user preference = %q, want en-US", got)
	}
	// Invalid explicit & empty user fall back to ctx locale.
	if got := m.ResolveForUserRequest(ctxZh, "fr-FR", "", "en-US"); got != i18n.LocaleZhCN {
		t.Fatalf("ctx fallback = %q, want zh-CN", got)
	}
	// Empty ctx falls back to Accept-Language header.
	if got := m.ResolveForUserRequest(t.Context(), "", "", "zh-TW,zh;q=0.9"); got != i18n.LocaleZhHK {
		t.Fatalf("Accept-Language fallback = %q, want zh-HK", got)
	}
	// Nothing matches -> DefaultLocale.
	if got := m.ResolveForUserRequest(t.Context(), "", "", "fr-FR"); got != i18n.LocaleEnUS {
		t.Fatalf("default fallback = %q, want en-US", got)
	}

	// Anonymous waterfall.
	if got := m.ResolveForAnonymousRequest(ctxZh, "en-GB", "zh-CN"); got != i18n.LocaleEnUS {
		t.Fatalf("anon explicit = %q, want en-US", got)
	}
	if got := m.ResolveForAnonymousRequest(ctxZh, "", "en-US"); got != i18n.LocaleZhCN {
		t.Fatalf("anon ctx = %q, want zh-CN", got)
	}
	if got := m.ResolveForAnonymousRequest(t.Context(), "", "zh-HK"); got != i18n.LocaleZhHK {
		t.Fatalf("anon header = %q, want zh-HK", got)
	}
}
