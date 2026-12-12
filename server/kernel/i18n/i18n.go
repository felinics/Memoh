// Package i18n provides BCP 47 / RFC 4647 / RFC 9110 locale configuration, negotiation, and request context propagation.
package i18n

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"

	"golang.org/x/text/language"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// Canonical platform BCP 47 locale tags and error codes.
const (
	// LocaleEnUS is the canonical American English BCP 47 tag.
	LocaleEnUS = "en-US"
	// LocaleZhCN is the canonical Simplified Chinese BCP 47 tag.
	LocaleZhCN = "zh-CN"
	// LocaleZhHK is the canonical Traditional Chinese (Hong Kong) BCP 47 tag.
	LocaleZhHK = "zh-HK"
	// LocaleJaJP is the canonical Japanese BCP 47 tag.
	LocaleJaJP = "ja-JP"

	// CodeUnsupportedLocale is returned when a requested locale is invalid or unsupported.
	CodeUnsupportedLocale = "i18n.unsupported_locale"
)

var (
	defaultMatcherOnce sync.Once
	defaultMatcherInst *Matcher
)

// Config configures the platform default fallback locale and ordered supported BCP 47 locale tags.
type Config struct {
	// DefaultLocale is the fallback canonical BCP 47 locale tag when no preference matches.
	DefaultLocale string `json:"default_locale" doc:"Fallback canonical BCP 47 locale tag when no user or request preference matches"`
	// SupportedLocales lists the ordered supported canonical BCP 47 locale tags.
	SupportedLocales []string `json:"supported_locales" doc:"Ordered list of supported canonical BCP 47 locale tags"`
}

// Matcher negotiates BCP 47 locale tags and HTTP Accept-Language headers against a validated Config.
type Matcher struct {
	matcher       language.Matcher
	canonical     []string
	defaultLocale string
	supported     []string
}

type localeContextKey struct{}

// DefaultConfig returns the default platform locale configuration (en-US fallback, all 4 compiled locales supported).
func DefaultConfig() Config {
	return Config{
		DefaultLocale:    LocaleEnUS,
		SupportedLocales: []string{LocaleEnUS, LocaleZhCN, LocaleZhHK, LocaleJaJP},
	}
}

// DefaultMatcher returns a pre-built Matcher for DefaultConfig().
func DefaultMatcher() *Matcher {
	defaultMatcherOnce.Do(func() {
		m, err := NewMatcher(DefaultConfig())
		if err != nil {
			panic(err)
		}
		defaultMatcherInst = m
	})
	return defaultMatcherInst
}

// NewMatcher validates cfg and builds an RFC 4647 locale matcher with cfg.DefaultLocale as the fallback tag.
func NewMatcher(cfg Config) (*Matcher, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	defTrimmed := strings.TrimSpace(cfg.DefaultLocale)
	supported := make([]string, 0, len(cfg.SupportedLocales))
	defCanonical := defTrimmed
	for _, raw := range cfg.SupportedLocales {
		trimmed := strings.TrimSpace(raw)
		supported = append(supported, trimmed)
		if strings.EqualFold(trimmed, defTrimmed) {
			defCanonical = trimmed
		}
	}

	// Place DefaultLocale at index 0 so language.Matcher uses it as the RFC 4647 fallback.
	tags, canonical := buildMatcherTags(defCanonical, supported)

	return &Matcher{
		matcher:       language.NewMatcher(tags),
		canonical:     canonical,
		defaultLocale: defCanonical,
		supported:     supported,
	}, nil
}

func buildMatcherTags(defCanonical string, supported []string) ([]language.Tag, []string) {
	tags := make([]language.Tag, 0, len(supported)+1)
	canonical := make([]string, 0, len(supported)+1)
	tags = append(tags, language.MustParse(defCanonical))
	canonical = append(canonical, defCanonical)

	hasExplicitHantOrTW := isExplicitTraditionalTag(defCanonical)
	var firstHantCanonical string
	if isTraditionalChineseLocale(defCanonical) {
		firstHantCanonical = defCanonical
	}
	for _, loc := range supported {
		if strings.EqualFold(loc, defCanonical) {
			continue
		}
		tags = append(tags, language.MustParse(loc))
		canonical = append(canonical, loc)
		hasExplicitHantOrTW = hasExplicitHantOrTW || isExplicitTraditionalTag(loc)
		if firstHantCanonical == "" && isTraditionalChineseLocale(loc) {
			firstHantCanonical = loc
		}
	}
	// Work around golang.org/x/text/language matching zh-TW/zh-Hant to zh-CN ahead of zh-HK
	// when zh-Hant/zh-TW is not explicitly listed in the matcher table.
	if firstHantCanonical != "" && !hasExplicitHantOrTW {
		tags = append(tags, language.TraditionalChinese)
		canonical = append(canonical, firstHantCanonical)
	}
	return tags, canonical
}

func isExplicitTraditionalTag(loc string) bool {
	return strings.EqualFold(loc, "zh-Hant") || strings.EqualFold(loc, "zh-TW")
}

func isTraditionalChineseLocale(loc string) bool {
	tag, err := language.Parse(loc)
	if err != nil {
		return false
	}
	base, _ := tag.Base()
	zhBase, _ := language.Chinese.Base()
	script, _ := tag.Script()
	return base == zhBase && script == language.MustParseScript("Hant")
}

// Validate verifies DefaultLocale and SupportedLocales are valid, unique BCP 47 tags and that DefaultLocale is supported.
func (c Config) Validate() error {
	var errs []error

	defTrimmed := strings.TrimSpace(c.DefaultLocale)
	if defTrimmed == "" {
		errs = append(errs, errors.New("i18n: default_locale is required"))
	} else if _, err := language.Parse(defTrimmed); err != nil {
		errs = append(errs, errors.New("i18n: default_locale must be a valid BCP 47 tag"))
	}

	if len(c.SupportedLocales) == 0 {
		errs = append(errs, errors.New("i18n: supported_locales must not be empty"))
	}

	seen := make(map[string]struct{}, len(c.SupportedLocales))
	hasDefault := false
	for _, raw := range c.SupportedLocales {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			errs = append(errs, errors.New("i18n: supported_locales must not contain empty locale"))
			continue
		}
		if _, err := language.Parse(trimmed); err != nil {
			errs = append(errs, errors.New("i18n: supported_locales contains invalid BCP 47 tag"))
			continue
		}
		lower := strings.ToLower(trimmed)
		if _, dup := seen[lower]; dup {
			errs = append(errs, errors.New("i18n: supported_locales must not contain duplicate locales"))
			continue
		}
		seen[lower] = struct{}{}
		if defTrimmed != "" && strings.EqualFold(trimmed, defTrimmed) {
			hasDefault = true
		}
	}

	if defTrimmed != "" && len(c.SupportedLocales) > 0 && !hasDefault {
		errs = append(errs, errors.New("i18n: supported_locales must include default_locale"))
	}

	return errors.Join(errs...)
}

// DefaultLocale returns the canonical fallback locale configured on the matcher.
func (m *Matcher) DefaultLocale() string {
	return m.effective().defaultLocale
}

// SupportedLocales returns a defensive copy of the configured supported canonical locales.
func (m *Matcher) SupportedLocales() []string {
	return slices.Clone(m.effective().supported)
}

// MatchTag parses raw as a BCP 47 tag and negotiates it to a configured canonical locale.
func (m *Matcher) MatchTag(raw string) (string, bool) {
	eff := m.effective()
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	tag, err := language.Parse(trimmed)
	if err != nil {
		return "", false
	}
	_, idx, conf := eff.matcher.Match(tag)
	if conf == language.No || idx < 0 || idx >= len(eff.canonical) {
		return "", false
	}
	return eff.canonical[idx], true
}

// ValidateSupported verifies raw negotiates to a configured locale or returns KindInvalidInput.
func (m *Matcher) ValidateSupported(raw string) (string, error) {
	if loc, ok := m.MatchTag(raw); ok {
		return loc, nil
	}
	if strings.TrimSpace(raw) == "" {
		return "", apperr.FieldError(
			CodeUnsupportedLocale,
			"unsupported or invalid locale",
			"locale",
			apperr.ViolationRequired,
			"locale is required",
		)
	}
	return "", apperr.FieldErrorWithParams(
		CodeUnsupportedLocale,
		"unsupported or invalid locale",
		"locale",
		apperr.ViolationNotAllowed,
		"must be a supported locale",
		map[string]string{"supported": strings.Join(m.SupportedLocales(), ",")},
	)
}

// MatchAcceptLanguage parses an RFC 9110 Accept-Language header and negotiates it against supported locales.
func (m *Matcher) MatchAcceptLanguage(header string) (string, bool) {
	eff := m.effective()
	trimmed := strings.TrimSpace(header)
	if trimmed == "" {
		return "", false
	}
	tags, _, err := language.ParseAcceptLanguage(trimmed)
	if err != nil || len(tags) == 0 {
		return "", false
	}
	_, idx, conf := eff.matcher.Match(tags...)
	if conf == language.No || idx < 0 || idx >= len(eff.canonical) {
		return "", false
	}
	return eff.canonical[idx], true
}

// Normalize maps raw to a supported canonical locale, falling back to DefaultLocale.
func (m *Matcher) Normalize(raw string) string {
	if loc, ok := m.MatchTag(raw); ok {
		return loc
	}
	return m.DefaultLocale()
}

// ResolveForUserRequest applies the standard 4-step user locale waterfall:
// 1. explicitLocale, 2. persisted userLocale, 3. context locale or Accept-Language header, 4. DefaultLocale.
func (m *Matcher) ResolveForUserRequest(ctx context.Context, explicitLocale, userLocale, acceptLanguageHeader string) string {
	if loc, ok := m.MatchTag(explicitLocale); ok {
		return loc
	}
	if loc, ok := m.MatchTag(userLocale); ok {
		return loc
	}
	if ctxLoc, ok := LocaleFromContext(ctx); ok {
		if loc, ok := m.MatchTag(ctxLoc); ok {
			return loc
		}
	}
	if loc, ok := m.MatchAcceptLanguage(acceptLanguageHeader); ok {
		return loc
	}
	return m.DefaultLocale()
}

// ResolveForAnonymousRequest applies the anonymous locale waterfall:
// 1. explicitLocale, 2. context locale or Accept-Language header, 3. DefaultLocale.
func (m *Matcher) ResolveForAnonymousRequest(ctx context.Context, explicitLocale, acceptLanguageHeader string) string {
	if loc, ok := m.MatchTag(explicitLocale); ok {
		return loc
	}
	if ctxLoc, ok := LocaleFromContext(ctx); ok {
		if loc, ok := m.MatchTag(ctxLoc); ok {
			return loc
		}
	}
	if loc, ok := m.MatchAcceptLanguage(acceptLanguageHeader); ok {
		return loc
	}
	return m.DefaultLocale()
}

// WithLocale attaches a negotiated canonical locale string to ctx.
func WithLocale(ctx context.Context, locale string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	trimmed := strings.TrimSpace(locale)
	if trimmed == "" {
		return ctx
	}
	return context.WithValue(ctx, localeContextKey{}, trimmed)
}

// LocaleFromContext returns the negotiated locale attached to ctx, if present.
func LocaleFromContext(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	loc, ok := ctx.Value(localeContextKey{}).(string)
	if !ok || strings.TrimSpace(loc) == "" {
		return "", false
	}
	return loc, true
}

func (m *Matcher) effective() *Matcher {
	if m == nil || len(m.canonical) == 0 {
		return DefaultMatcher()
	}
	return m
}
