// Package templates implements the pure plain-text InboxTemplateEngine backed by
// embedded text/template assets, kernel/i18n JSON catalogs, and spi.InboxTemplatePack extensions.
package templates

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"strings"
	texttemplate "text/template"
	"unicode"

	"github.com/felinics/memoh/v2/server/kernel/i18n"
)

var (
	reSchemePrefix = regexp.MustCompile(`(?i)\bhttps?://|\bwww\.`)
	reDomainDot    = regexp.MustCompile(`([A-Za-z0-9-])\.([A-Za-z]{2,24}\b)`)
)

// SanitizeLine strips CR, LF, NUL, and control characters from single-line inbox titles and tokens.
func SanitizeLine(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if r == '\r' || r == '\n' || r == 0 || unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// DefangDisplayText neutralizes URL schemes and domain-like dots inside user-controlled display names
// so untrusted strings cannot turn inbox notices into clickable phishing lures.
func DefangDisplayText(raw string) string {
	cleaned := SanitizeLine(raw)
	cleaned = reSchemePrefix.ReplaceAllString(cleaned, "")
	for reDomainDot.MatchString(cleaned) {
		cleaned = reDomainDot.ReplaceAllString(cleaned, "$1[.]$2")
	}
	return strings.TrimSpace(cleaned)
}

func buildTemplateFuncs(cat *i18n.Catalog, locale string) texttemplate.FuncMap {
	funcs := cat.TemplateFuncs(locale)
	maps.Copy(funcs, texttemplate.FuncMap{
		"dict":      templateDict,
		"default":   templateDefault,
		"join":      strings.Join,
		"upper":     strings.ToUpper,
		"lower":     strings.ToLower,
		"trim":      strings.TrimSpace,
		"replace":   strings.ReplaceAll,
		"hasPrefix": strings.HasPrefix,
		"hasSuffix": strings.HasSuffix,
		"contains":  strings.Contains,
		"add":       func(a, b int) int { return a + b },
		"sub":       func(a, b int) int { return a - b },
		"mul":       func(a, b int) int { return a * b },
		"div":       templateDiv,
	})
	return funcs
}

func templateDict(values ...any) (map[string]any, error) {
	if len(values)%2 != 0 {
		return nil, errors.New("templates: dict requires an even number of key/value arguments")
	}
	out := make(map[string]any, len(values)/2)
	for i := 0; i < len(values); i += 2 {
		key, ok := values[i].(string)
		if !ok {
			return nil, fmt.Errorf("templates: dict key %d must be string, got %T", i, values[i])
		}
		out[key] = values[i+1]
	}
	return out, nil
}

func templateDefault(fallback, val any) any {
	if isEmptyTemplateValue(val) {
		return fallback
	}
	return val
}

func isEmptyTemplateValue(val any) bool {
	if val == nil {
		return true
	}
	switch v := val.(type) {
	case string:
		return strings.TrimSpace(v) == ""
	case bool:
		return !v
	}
	rv := reflect.ValueOf(val)
	switch rv.Kind() {
	case reflect.Slice, reflect.Map, reflect.Array:
		return rv.Len() == 0
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return rv.Int() == 0
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return rv.Uint() == 0
	case reflect.Float32, reflect.Float64:
		return rv.Float() == 0
	default:
		return false
	}
}

func templateDiv(a, b int) int {
	if b == 0 {
		return 0
	}
	return a / b
}
