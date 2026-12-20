package i18n_test

import (
	"bytes"
	htmltemplate "html/template"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	texttemplate "text/template"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/i18n"
)

func sampleFourLocaleFS() fstest.MapFS {
	return fstest.MapFS{
		"locales/en-US.json": {
			Data: []byte(`{
				"_meta": {"dir": "ltr", "font_family": "Inter, sans-serif"},
				"auth.otp.subject": "Your verification code is {code}",
				"auth.otp.expires": "This code expires in {minutes} minutes for {app_name}.",
				"tenant.members.count": {"one": "{count} member", "other": "{count} members"},
				"nested": {
					"greeting": "Hello {name}"
				}
			}`),
		},
		"locales/zh-CN.json": {
			Data: []byte(`{
				"_meta": {"dir": "ltr", "font_family": "PingFang SC, sans-serif"},
				"auth.otp.subject": "您的验证码是 {code}",
				"auth.otp.expires": "此验证码将在 {minutes} 分钟后失效（{app_name}）。",
				"tenant.members.count": {"other": "{count} 位成员"},
				"nested": {
					"greeting": "你好，{name}"
				}
			}`),
		},
		"locales/zh-HK.json": {
			Data: []byte(`{
				"_meta": {"dir": "ltr", "font_family": "PingFang HK, sans-serif"},
				"auth.otp.subject": "您的驗證碼係 {code}",
				"auth.otp.expires": "此驗證碼將於 {minutes} 分鐘後失效（{app_name}）。",
				"tenant.members.count": {"other": "{count} 位成員"},
				"nested": {
					"greeting": "你好，{name}"
				}
			}`),
		},
		"locales/ja-JP.json": {
			Data: []byte(`{
				"_meta": {"dir": "ltr", "font_family": "Hiragino Sans, sans-serif"},
				"auth.otp.subject": "確認コードは {code} です",
				"auth.otp.expires": "{app_name} のコードは {minutes} 分後に失効します。",
				"tenant.members.count": {"other": "{count} 人のメンバー"},
				"nested": {
					"greeting": "こんにちは、{name} さん"
				}
			}`),
		},
	}
}

func TestCatalogLoadLookupAndPlaceholders(t *testing.T) {
	t.Parallel()

	cat, err := i18n.LoadCatalogFS(sampleFourLocaleFS(), "locales")
	if err != nil {
		t.Fatalf("LoadCatalogFS: %v", err)
	}

	gotLocales := cat.Locales()
	wantLocales := []string{i18n.LocaleEnUS, i18n.LocaleJaJP, i18n.LocaleZhCN, i18n.LocaleZhHK}
	if !slices.Equal(gotLocales, wantLocales) {
		t.Fatalf("Locales() = %v, want %v", gotLocales, wantLocales)
	}

	// Single-pass substitution with alternating key/value args.
	if got := cat.T("en-US", "auth.otp.subject", "code", "482910"); got != "Your verification code is 482910" {
		t.Fatalf("T(en-US, subject) = %q", got)
	}
	if got := cat.T("zh-CN", "auth.otp.subject", map[string]any{"code": "482910"}); got != "您的验证码是 482910" {
		t.Fatalf("T(zh-CN, subject) = %q", got)
	}
	if got := cat.T("zh-HK", "nested.greeting", "name", "Alex"); got != "你好，Alex" {
		t.Fatalf("T(zh-HK, nested.greeting) = %q", got)
	}
	if got := cat.T("ja-JP", "nested.greeting", "name", "Ken"); got != "こんにちは、Ken さん" {
		t.Fatalf("T(ja-JP, nested.greeting) = %q", got)
	}

	// Single-pass guarantee: value containing "{app_name}" must NEVER be double-substituted.
	gotNoDouble := cat.T("en-US", "auth.otp.expires", "minutes", "{app_name}", "app_name", "Acme")
	wantNoDouble := "This code expires in {app_name} minutes for Acme."
	if gotNoDouble != wantNoDouble {
		t.Fatalf("double substitution detected: got %q, want %q", gotNoDouble, wantNoDouble)
	}

	// Unsupplied placeholder stays verbatim.
	if got := cat.T("en-US", "auth.otp.subject"); got != "Your verification code is {code}" {
		t.Fatalf("unsupplied placeholder = %q", got)
	}

	// Missing key returns ("", false) in Lookup and key verbatim in T.
	if val, ok := cat.Lookup("en-US", "missing.key", nil); ok || val != "" {
		t.Fatalf("Lookup(missing) = (%q, %v), want (\"\", false)", val, ok)
	}
	if got := cat.T("en-US", "missing.key"); got != "missing.key" {
		t.Fatalf("T(missing) = %q, want missing.key", got)
	}

	// Locale negotiation fallback (en-GB -> en-US, fr-FR -> default en-US).
	if got := cat.T("en-GB", "auth.otp.subject", "code", "999"); got != "Your verification code is 999" {
		t.Fatalf("en-GB negotiation = %q", got)
	}
	if got := cat.T("fr-FR", "auth.otp.subject", "code", "999"); got != "Your verification code is 999" {
		t.Fatalf("fr-FR fallback = %q", got)
	}
}

func TestCatalogPluralizationAndMeta(t *testing.T) {
	t.Parallel()

	fsys := sampleFourLocaleFS()
	fsys["locales/ar-SA.json"] = &fstest.MapFile{
		Data: []byte(`{
			"_meta": {"dir": "rtl", "font_family": "Tahoma, sans-serif"},
			"auth.otp.subject": "OTP {code}",
			"auth.otp.expires": "{minutes} / {app_name}",
			"tenant.members.count": {
				"zero": "0 members",
				"one": "1 member",
				"two": "2 members",
				"few": "{count} few members",
				"many": "{count} many members",
				"other": "{count} other members"
			},
			"nested.greeting": "Hi {name}"
		}`),
	}

	cat, err := i18n.LoadCatalogFS(fsys, "locales")
	if err != nil {
		t.Fatalf("LoadCatalogFS: %v", err)
	}

	// English cardinal plurals.
	if got := cat.TPlural("en-US", "tenant.members.count", 0); got != "0 members" {
		t.Fatalf("en-US count=0: %q", got)
	}
	if got := cat.TPlural("en-US", "tenant.members.count", 1); got != "1 member" {
		t.Fatalf("en-US count=1: %q", got)
	}
	if got := cat.TPlural("en-US", "tenant.members.count", 5); got != "5 members" {
		t.Fatalf("en-US count=5: %q", got)
	}
	if got := cat.TPlural("en-US", "tenant.members.count", -1); got != "-1 member" {
		t.Fatalf("en-US count=-1: %q", got)
	}

	// CJK cardinal plurals ("other").
	if got := cat.TPlural("zh-CN", "tenant.members.count", 1); got != "1 位成员" {
		t.Fatalf("zh-CN count=1: %q", got)
	}
	if got := cat.TPlural("ja-JP", "tenant.members.count", 3); got != "3 人のメンバー" {
		t.Fatalf("ja-JP count=3: %q", got)
	}

	// Arabic CLDR 6-form cardinal plurals (zero, one, two, few, many, other).
	if got := cat.TPlural("ar-SA", "tenant.members.count", 0); got != "0 members" {
		t.Fatalf("ar-SA count=0: %q", got)
	}
	if got := cat.TPlural("ar-SA", "tenant.members.count", 2); got != "2 members" {
		t.Fatalf("ar-SA count=2: %q", got)
	}
	if got := cat.TPlural("ar-SA", "tenant.members.count", 5); got != "5 few members" {
		t.Fatalf("ar-SA count=5: %q", got)
	}
	if got := cat.TPlural("ar-SA", "tenant.members.count", 15); got != "15 many members" {
		t.Fatalf("ar-SA count=15: %q", got)
	}
	if got := cat.TPlural("ar-SA", "tenant.members.count", 100); got != "100 other members" {
		t.Fatalf("ar-SA count=100: %q", got)
	}

	// Meta dir & font_family.
	arMeta := cat.Meta("ar-SA")
	if arMeta.Dir != i18n.DirRTL || arMeta.FontFamily != "Tahoma, sans-serif" {
		t.Fatalf("ar-SA meta = %+v", arMeta)
	}
	enMeta := cat.Meta("en-US")
	if enMeta.Dir != i18n.DirLTR || enMeta.FontFamily != "Inter, sans-serif" {
		t.Fatalf("en-US meta = %+v", enMeta)
	}
	emptyMeta := i18n.NewCatalog().Meta("en-US")
	if emptyMeta.Dir != i18n.DirLTR {
		t.Fatalf("default meta dir = %q, want ltr", emptyMeta.Dir)
	}
}

func TestCatalogMergeRejectsCollisionsAtomically(t *testing.T) {
	t.Parallel()

	base, err := i18n.LoadCatalogFS(fstest.MapFS{
		"locales/en-US.json": {Data: []byte(`{"_meta": {"dir": "ltr"}, "core.hello": "Hello"}`)},
		"locales/zh-CN.json": {Data: []byte(`{"_meta": {"dir": "ltr"}, "core.hello": "你好"}`)},
	}, "locales")
	if err != nil {
		t.Fatalf("load base: %v", err)
	}

	ext, err := i18n.LoadCatalogFS(fstest.MapFS{
		"locales/en-US.json": {Data: []byte(`{"_meta": {"dir": "ltr"}, "ext.title": "Extension"}`)},
		"locales/zh-CN.json": {Data: []byte(`{"_meta": {"dir": "ltr"}, "ext.title": "扩展"}`)},
	}, "locales")
	if err != nil {
		t.Fatalf("load ext: %v", err)
	}

	if mergeErr := base.Merge(ext); mergeErr != nil {
		t.Fatalf("disjoint Merge failed: %v", mergeErr)
	}
	if got := base.T("zh-CN", "ext.title"); got != "扩展" {
		t.Fatalf("merged key = %q, want 扩展", got)
	}

	// Conflicting pack has one new key AND one colliding key: Merge must reject and remain atomic.
	conflict, err := i18n.LoadCatalogFS(fstest.MapFS{
		"locales/en-US.json": {Data: []byte(`{"ext.new": "Should not leak", "core.hello": "Hijacked"}`)},
	}, "locales")
	if err != nil {
		t.Fatalf("load conflict: %v", err)
	}
	err = base.Merge(conflict)
	if err == nil {
		t.Fatal("expected Merge collision error, got nil")
	}
	if !strings.Contains(err.Error(), "core.hello") || !strings.Contains(err.Error(), "en-US") {
		t.Fatalf("collision error %q should mention conflicting key and locale", err.Error())
	}
	if _, leaked := base.Lookup("en-US", "ext.new", nil); leaked {
		t.Fatal("failed Merge partially mutated target catalog")
	}
	if got := base.T("en-US", "core.hello"); got != "Hello" {
		t.Fatalf("existing key overwritten on failed Merge: %q", got)
	}
}

func TestCatalogOverrideDirAndTraversalSafety(t *testing.T) {
	t.Parallel()

	base, err := i18n.LoadCatalogFS(sampleFourLocaleFS(), "locales")
	if err != nil {
		t.Fatalf("load base: %v", err)
	}

	overrideDir := t.TempDir()
	// Override one key in en-US and add a brand-new locale fr-FR with partial keys.
	if writeErr := os.WriteFile(filepath.Join(overrideDir, "en-US.json"), []byte(`{
		"auth.otp.subject": "Custom code: {code}"
	}`), 0o600); writeErr != nil {
		t.Fatalf("write en-US override: %v", writeErr)
	}
	if writeErr := os.WriteFile(filepath.Join(overrideDir, "fr-FR.json"), []byte(`{
		"_meta": {"dir": "ltr", "font_family": "Georgia, serif"},
		"auth.otp.subject": "Votre code est {code}"
	}`), 0o600); writeErr != nil {
		t.Fatalf("write fr-FR override: %v", writeErr)
	}

	overrideCat, err := i18n.LoadOverrideDir(overrideDir)
	if err != nil {
		t.Fatalf("LoadOverrideDir: %v", err)
	}
	base.ApplyOverrides(overrideCat)

	if got := base.T("en-US", "auth.otp.subject", "code", "777"); got != "Custom code: 777" {
		t.Fatalf("overridden en-US = %q", got)
	}
	// Non-overridden key remains intact.
	if got := base.T("en-US", "nested.greeting", "name", "Sam"); got != "Hello Sam" {
		t.Fatalf("non-overridden key = %q", got)
	}
	// Brand-new locale fr-FR works AND falls back to en-US for unprovided keys!
	if got := base.T("fr-FR", "auth.otp.subject", "code", "777"); got != "Votre code est 777" {
		t.Fatalf("new fr-FR key = %q", got)
	}
	if got := base.T("fr-FR", "nested.greeting", "name", "Sam"); got != "Hello Sam" {
		t.Fatalf("new fr-FR fallback key = %q, want Hello Sam", got)
	}

	// Verify os.OpenRoot blocks symlink escape outside override directory.
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.json")
	if err := os.WriteFile(outsideFile, []byte(`{"leaked": "secret"}`), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	escapeDir := t.TempDir()
	if err := os.Symlink(outsideFile, filepath.Join(escapeDir, "en-US.json")); err != nil {
		t.Fatalf("create escape symlink: %v", err)
	}
	if _, err := i18n.LoadOverrideDir(escapeDir); err == nil {
		t.Fatal("expected os.OpenRoot to reject symlink escaping override directory")
	}
}

func TestCatalogVerifyCompleteness(t *testing.T) {
	t.Parallel()

	t.Run("valid_four_locales", func(t *testing.T) {
		t.Parallel()
		cat, err := i18n.LoadCatalogFS(sampleFourLocaleFS(), "locales")
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		if err := cat.VerifyCompleteness("en-US", "zh-CN", "zh-HK", "ja-JP"); err != nil {
			t.Fatalf("VerifyCompleteness failed on valid catalog: %v", err)
		}
	})

	t.Run("missing_required_locale", func(t *testing.T) {
		t.Parallel()
		cat, err := i18n.LoadCatalogFS(sampleFourLocaleFS(), "locales")
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		err = cat.VerifyCompleteness("en-US", "ko-KR")
		if err == nil || !strings.Contains(err.Error(), "ko-KR") {
			t.Fatalf("expected missing ko-KR error, got %v", err)
		}
	})

	t.Run("missing_key_and_empty_value", func(t *testing.T) {
		t.Parallel()
		cat, err := i18n.LoadCatalogFS(fstest.MapFS{
			"locales/en-US.json": {Data: []byte(`{"a": "Alpha", "b": "Beta"}`)},
			"locales/zh-CN.json": {Data: []byte(`{"a": "   "}`)},
		}, "locales")
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		err = cat.VerifyCompleteness("en-US", "zh-CN")
		if err == nil || !strings.Contains(err.Error(), `missing key "b"`) || !strings.Contains(err.Error(), `empty value for key "a"`) {
			t.Fatalf("expected missing key and empty value errors, got %v", err)
		}
	})

	t.Run("placeholder_mismatch", func(t *testing.T) {
		t.Parallel()
		cat, err := i18n.LoadCatalogFS(fstest.MapFS{
			"locales/en-US.json": {Data: []byte(`{"msg": "Expires in {minutes} min for {app}"}`)},
			"locales/zh-CN.json": {Data: []byte(`{"msg": "{mins} 分钟后失效（{app}）"}`)},
		}, "locales")
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		err = cat.VerifyCompleteness("en-US", "zh-CN")
		if err == nil || !strings.Contains(err.Error(), "placeholder mismatch") {
			t.Fatalf("expected placeholder mismatch error, got %v", err)
		}
	})

	t.Run("plural_vs_scalar_shape_mismatch", func(t *testing.T) {
		t.Parallel()
		cat, err := i18n.LoadCatalogFS(fstest.MapFS{
			"locales/en-US.json": {Data: []byte(`{"items": {"one": "{count} item", "other": "{count} items"}}`)},
			"locales/zh-CN.json": {Data: []byte(`{"items": "{count} 项"}`)},
		}, "locales")
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		err = cat.VerifyCompleteness("en-US", "zh-CN")
		if err == nil || !strings.Contains(err.Error(), "shape mismatch") {
			t.Fatalf("expected shape mismatch error, got %v", err)
		}
	})
}

func TestCatalogTemplateFuncsExecution(t *testing.T) {
	t.Parallel()

	cat, err := i18n.LoadCatalogFS(sampleFourLocaleFS(), "locales")
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	ts := time.Date(2026, time.December, 3, 7, 30, 0, 0, time.UTC)
	data := map[string]any{
		"Locale": "zh-CN",
		"Code":   "654321",
		"Count":  int64(3),
		"Amount": int64(8800),
		"Curr":   "CNY",
		"At":     ts,
		"TZ":     "Asia/Shanghai",
		"Total":  int64(12345),
	}

	// Bound TemplateFuncs in html/template.
	htmlSrc := `<p>{{ t "auth.otp.subject" "code" .Code }}|{{ tPlural "tenant.members.count" .Count }}|{{ localizeMoney .Amount .Curr }}|{{ localizeDate .At .TZ }}|{{ localizeDateTime .At .TZ }}|{{ localizeNumber .Total }}</p>`
	htmlTpl, err := htmltemplate.New("email").Funcs(cat.TemplateFuncs("zh-CN")).Parse(htmlSrc)
	if err != nil {
		t.Fatalf("parse html template: %v", err)
	}
	var htmlOut bytes.Buffer
	if execErr := htmlTpl.Execute(&htmlOut, data); execErr != nil {
		t.Fatalf("execute html template: %v", execErr)
	}
	gotHTML := htmlOut.String()
	for _, want := range []string{"您的验证码是 654321", "3 位成员", "￥88.00", "2026年12月3日", "2026年12月3日 15:30（UTC&#43;8）", "12,345"} {
		if !strings.Contains(gotHTML, want) {
			t.Fatalf("bound html output %q missing %q", gotHTML, want)
		}
	}

	// Unbound TemplateFuncsWithLocale in text/template.
	txtSrc := `{{ t .Locale "auth.otp.subject" "code" .Code }} | {{ tPlural .Locale "tenant.members.count" .Count }} | {{ localizeDate .Locale .At .TZ }}`
	txtTpl, err := texttemplate.New("txt").Funcs(cat.TemplateFuncsWithLocale()).Parse(txtSrc)
	if err != nil {
		t.Fatalf("parse text template: %v", err)
	}
	var txtOut bytes.Buffer
	if err := txtTpl.Execute(&txtOut, data); err != nil {
		t.Fatalf("execute text template: %v", err)
	}
	if got := txtOut.String(); got != "您的验证码是 654321 | 3 位成员 | 2026年12月3日" {
		t.Fatalf("unbound text output = %q", got)
	}
}
