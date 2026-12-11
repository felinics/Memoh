package i18n

import (
	"errors"
	"fmt"
	"html/template"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"unicode"

	"golang.org/x/text/feature/plural"
	"golang.org/x/text/language"
)

const (
	metaKeyName = "_meta"

	// DirLTR is the left-to-right text direction metadata value.
	DirLTR = "ltr"
	// DirRTL is the right-to-left text direction metadata value.
	DirRTL = "rtl"

	pluralFormZero  = "zero"
	pluralFormOne   = "one"
	pluralFormTwo   = "two"
	pluralFormFew   = "few"
	pluralFormMany  = "many"
	pluralFormOther = "other"
)

var validPluralForms = map[string]struct{}{
	pluralFormZero:  {},
	pluralFormOne:   {},
	pluralFormTwo:   {},
	pluralFormFew:   {},
	pluralFormMany:  {},
	pluralFormOther: {},
}

// LocaleMeta describes display metadata declared under the optional "_meta" object in a locale JSON file.
type LocaleMeta struct {
	// Dir is the text direction for the locale ("ltr" or "rtl", defaulting to "ltr").
	Dir string `json:"dir,omitempty"`
	// FontFamily is an optional CSS font stack override for the locale.
	FontFamily string `json:"font_family,omitempty"`
}

// Catalog stores localized JSON message bundles, locale metadata, CLDR plural forms, and placeholder interpolation.
type Catalog struct {
	mu            sync.RWMutex
	defaultLocale string
	locales       map[string]*localeBundle
	matcher       *Matcher
}

type localeBundle struct {
	meta     LocaleMeta
	messages map[string]messageEntry
}

type messageEntry struct {
	isPlural bool
	scalar   string
	plural   map[string]string
}

// NewCatalog returns an empty Catalog configured with LocaleEnUS as its fallback locale.
func NewCatalog() *Catalog {
	return &Catalog{
		defaultLocale: LocaleEnUS,
		locales:       make(map[string]*localeBundle),
	}
}

// DefaultLocale returns the catalog's fallback canonical locale tag.
func (c *Catalog) DefaultLocale() string {
	if c == nil {
		return LocaleEnUS
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.defaultLocale == "" {
		return LocaleEnUS
	}
	return c.defaultLocale
}

// SetDefaultLocale configures the fallback BCP 47 locale tag used when a key is absent in the requested locale.
func (c *Catalog) SetDefaultLocale(locale string) error {
	trimmed := strings.TrimSpace(locale)
	if trimmed == "" {
		return errors.New("i18n: default locale is required")
	}
	if _, err := language.Parse(trimmed); err != nil {
		return fmt.Errorf("i18n: invalid default locale %q: %w", trimmed, err)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.defaultLocale = trimmed
	c.rebuildMatcherLocked()
	return nil
}

// Locales returns the sorted canonical BCP 47 locale tags loaded in the catalog.
func (c *Catalog) Locales() []string {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return sortedKeys(c.locales)
}

// Merge combines another catalog pack into c, rejecting any duplicate message key collisions in the same locale.
func (c *Catalog) Merge(other *Catalog) error {
	if other == nil {
		return nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	other.mu.RLock()
	defer other.mu.RUnlock()

	if err := checkMergeConflicts(c.locales, other.locales); err != nil {
		return err
	}
	applyBundles(c.locales, other.locales, false)
	c.rebuildMatcherLocked()
	return nil
}

// ApplyOverrides overlays override onto c, overwriting matching keys and adding new locales or keys.
func (c *Catalog) ApplyOverrides(override *Catalog) {
	if c == nil || override == nil {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	override.mu.RLock()
	defer override.mu.RUnlock()

	applyBundles(c.locales, override.locales, true)
	c.rebuildMatcherLocked()
}

// Meta returns display metadata for locale with Dir defaulting to "ltr".
func (c *Catalog) Meta(locale string) LocaleMeta {
	meta := LocaleMeta{Dir: DirLTR}
	if c == nil {
		return meta
	}

	c.mu.RLock()
	defer c.mu.RUnlock()

	loc := c.resolveLocaleLocked(locale)
	if bundle, ok := c.locales[loc]; ok {
		if bundle.meta.Dir != "" {
			meta.Dir = bundle.meta.Dir
		}
		meta.FontFamily = bundle.meta.FontFamily
	}
	return meta
}

// Lookup resolves key for locale (falling back to DefaultLocale) and performs single-pass {name} substitution.
func (c *Catalog) Lookup(locale, key string, args map[string]any) (string, bool) {
	if c == nil || key == "" {
		return "", false
	}

	c.mu.RLock()
	entry, resolvedLocale, ok := c.lookupEntryLocked(locale, key)
	c.mu.RUnlock()
	if !ok {
		return "", false
	}

	raw := entry.scalar
	if entry.isPlural {
		count := 0
		if args != nil {
			if n, convOK := anyToInt64(args["count"]); convOK {
				count = int(n)
			}
		}
		raw = selectPluralForm(resolvedLocale, count, entry.plural)
	}
	return substitutePlaceholders(raw, args), true
}

// T translates key for locale using optional alternating key/value pairs or a single map[string]any.
// When key is not found, T returns key verbatim.
func (c *Catalog) T(locale, key string, args ...any) string {
	val, ok := c.Lookup(locale, key, argsToMap(args))
	if !ok {
		return key
	}
	return val
}

// TPlural translates a pluralized key for locale using CLDR cardinal rules for count and optional placeholder args.
// When key is not found, TPlural returns key verbatim.
func (c *Catalog) TPlural(locale, key string, count int, args ...any) string {
	if c == nil || key == "" {
		return key
	}

	c.mu.RLock()
	entry, resolvedLocale, ok := c.lookupEntryLocked(locale, key)
	c.mu.RUnlock()
	if !ok {
		return key
	}

	argMap := withCountArg(argsToMap(args), count)
	raw := entry.scalar
	if entry.isPlural {
		raw = selectPluralForm(resolvedLocale, count, entry.plural)
	}
	return substitutePlaceholders(raw, argMap)
}

// TemplateFuncs returns template functions bound to locale (with UTC as the default timezone for dates).
func (c *Catalog) TemplateFuncs(locale string) template.FuncMap {
	return c.TemplateFuncsWithTimezone(locale, "UTC")
}

// TemplateFuncsWithTimezone returns template functions bound to locale and default IANA timezone tz.
func (c *Catalog) TemplateFuncsWithTimezone(locale, tz string) template.FuncMap {
	return template.FuncMap{
		"t": func(key string, args ...any) string {
			return c.T(locale, key, args...)
		},
		"tPlural": func(key string, count any, args ...any) string {
			return c.TPlural(locale, key, anyToCountInt(count), args...)
		},
		"localizeMoney": func(minorUnits any, currencyCode string) string {
			return formatMoneyAny(locale, minorUnits, currencyCode)
		},
		"localizeDate": func(value any, overrideTZ ...string) string {
			return formatDateAny(locale, value, pickTimezone(tz, overrideTZ))
		},
		"localizeDateTime": func(value any, overrideTZ ...string) string {
			return formatDateTimeAny(locale, value, pickTimezone(tz, overrideTZ))
		},
		"localizeNumber": func(value any) string {
			return formatNumberAny(locale, value)
		},
	}
}

// TemplateFuncsWithLocale returns unbound template functions that accept locale as their first argument.
func (c *Catalog) TemplateFuncsWithLocale() template.FuncMap {
	return template.FuncMap{
		"t": func(locale, key string, args ...any) string {
			return c.T(locale, key, args...)
		},
		"tPlural": func(locale, key string, count any, args ...any) string {
			return c.TPlural(locale, key, anyToCountInt(count), args...)
		},
		"localizeMoney": formatMoneyAny,
		"localizeDate": func(locale string, value any, tz ...string) string {
			return formatDateAny(locale, value, pickTimezone("UTC", tz))
		},
		"localizeDateTime": func(locale string, value any, tz ...string) string {
			return formatDateTimeAny(locale, value, pickTimezone("UTC", tz))
		},
		"localizeNumber": formatNumberAny,
	}
}

func (c *Catalog) rebuildMatcherLocked() {
	if len(c.locales) == 0 {
		c.matcher = nil
		return
	}

	supported := sortedKeys(c.locales)
	def := supported[0]
	if canonicalDef, ok := c.findLocaleKeyLocked(c.defaultLocale); ok {
		def = canonicalDef
	}
	m, err := NewMatcher(Config{
		DefaultLocale:    def,
		SupportedLocales: supported,
	})
	if err == nil {
		c.matcher = m
	}
}

func (c *Catalog) findLocaleKeyLocked(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	if _, ok := c.locales[trimmed]; ok {
		return trimmed, true
	}
	for k := range c.locales {
		if strings.EqualFold(k, trimmed) {
			return k, true
		}
	}
	return "", false
}

func (c *Catalog) resolveLocaleLocked(raw string) string {
	if exact, ok := c.findLocaleKeyLocked(raw); ok {
		return exact
	}
	if c.matcher != nil {
		if matched, ok := c.matcher.MatchTag(raw); ok {
			return matched
		}
		return c.matcher.DefaultLocale()
	}
	return c.defaultLocale
}

func (c *Catalog) lookupEntryLocked(locale, key string) (messageEntry, string, bool) {
	resolved := c.resolveLocaleLocked(locale)
	if bundle, ok := c.locales[resolved]; ok {
		if entry, exists := bundle.messages[key]; exists {
			return entry, resolved, true
		}
	}
	defKey, hasDef := c.findLocaleKeyLocked(c.defaultLocale)
	if hasDef && defKey != resolved {
		if entry, exists := c.locales[defKey].messages[key]; exists {
			return entry, defKey, true
		}
	}
	return messageEntry{}, "", false
}

func selectPluralForm(locale string, count int, forms map[string]string) string {
	absCount := count
	if absCount < 0 {
		if absCount == math.MinInt {
			absCount = -(absCount % 10_000_000)
		} else {
			absCount = -absCount
		}
	}
	form := plural.Cardinal.MatchPlural(parseFormatTag(locale), absCount, 0, 0, 0, 0)
	if text, ok := forms[pluralFormName(form)]; ok {
		return text
	}
	return forms[pluralFormOther]
}

func pluralFormName(form plural.Form) string {
	switch form {
	case plural.Zero:
		return pluralFormZero
	case plural.One:
		return pluralFormOne
	case plural.Two:
		return pluralFormTwo
	case plural.Few:
		return pluralFormFew
	case plural.Many:
		return pluralFormMany
	case plural.Other:
		return pluralFormOther
	default:
		return pluralFormOther
	}
}

func argsToMap(args []any) map[string]any {
	if len(args) == 0 {
		return nil
	}
	if len(args) == 1 {
		if m, ok := args[0].(map[string]any); ok {
			return m
		}
		return nil
	}
	out := make(map[string]any, len(args)/2)
	for i := 0; i+1 < len(args); i += 2 {
		key, ok := args[i].(string)
		if !ok {
			key = fmt.Sprint(args[i])
		}
		out[key] = args[i+1]
	}
	return out
}

func withCountArg(args map[string]any, count int) map[string]any {
	if args == nil {
		return map[string]any{"count": count}
	}
	if _, exists := args["count"]; exists {
		return args
	}
	cloned := make(map[string]any, len(args)+1)
	maps.Copy(cloned, args)
	cloned["count"] = count
	return cloned
}

func substitutePlaceholders(tmpl string, args map[string]any) string {
	if len(args) == 0 || !strings.ContainsRune(tmpl, '{') {
		return tmpl
	}

	var sb strings.Builder
	sb.Grow(len(tmpl))

	for i := 0; i < len(tmpl); {
		relOpen := strings.IndexByte(tmpl[i:], '{')
		if relOpen < 0 {
			sb.WriteString(tmpl[i:])
			break
		}
		openIdx := i + relOpen
		sb.WriteString(tmpl[i:openIdx])

		name, endIdx, ok := scanPlaceholderAt(tmpl, openIdx)
		if ok {
			if val, exists := args[name]; exists {
				_, _ = fmt.Fprint(&sb, val)
				i = endIdx
				continue
			}
		}
		sb.WriteByte('{')
		i = openIdx + 1
	}
	return sb.String()
}

func scanPlaceholderAt(s string, openIdx int) (string, int, bool) {
	for j := openIdx + 1; j < len(s); j++ {
		ch := s[j]
		if ch == '{' {
			return "", 0, false
		}
		if ch == '}' {
			name := s[openIdx+1 : j]
			if isValidPlaceholderName(name) {
				return name, j + 1, true
			}
			return "", 0, false
		}
	}
	return "", 0, false
}

func isValidPlaceholderName(name string) bool {
	if name == "" {
		return false
	}
	for idx, r := range name {
		if idx == 0 && !unicode.IsLetter(r) && r != '_' {
			return false
		}
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' {
			return false
		}
	}
	return true
}

func pickTimezone(defaultTZ string, overrides []string) string {
	for _, candidate := range overrides {
		if trimmed := strings.TrimSpace(candidate); trimmed != "" {
			return trimmed
		}
	}
	return defaultTZ
}

func anyToCountInt(v any) int {
	if n, ok := anyToInt64(v); ok {
		return int(n)
	}
	return 0
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
