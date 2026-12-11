package i18n

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strings"

	"golang.org/x/text/language"
)

// LoadCatalogFS loads all "<bcp47>.json" message bundles from dir within fsys.
func LoadCatalogFS(fsys fs.FS, dir string) (*Catalog, error) {
	if fsys == nil {
		return nil, errors.New("i18n: catalog filesystem is nil")
	}
	cleanDir := cleanFSDir(dir)
	entries, err := fs.ReadDir(fsys, cleanDir)
	if err != nil {
		return nil, fmt.Errorf("i18n: read catalog dir %q: %w", cleanDir, err)
	}

	cat := NewCatalog()
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		if err := loadLocaleEntry(cat, fsys, cleanDir, entry.Name()); err != nil {
			return nil, err
		}
	}
	cat.rebuildMatcherLocked()
	return cat, nil
}

// LoadOverrideDir loads operator locale override JSON files from dir using a path-traversal-safe os.Root.
// If dir contains a "locales" subdirectory and no top-level JSON files, files are loaded from "locales".
func LoadOverrideDir(dir string) (*Catalog, error) {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return nil, errors.New("i18n: override directory path is required")
	}
	root, err := os.OpenRoot(trimmed)
	if err != nil {
		return nil, fmt.Errorf("i18n: open override dir: %w", err)
	}
	defer func() { _ = root.Close() }()

	rootFS := root.FS()
	hasTopJSON, err := dirHasJSONFiles(rootFS, ".")
	if err != nil {
		return nil, fmt.Errorf("i18n: scan override dir: %w", err)
	}
	if hasTopJSON {
		return LoadCatalogFS(rootFS, ".")
	}
	if info, statErr := fs.Stat(rootFS, "locales"); statErr == nil && info.IsDir() {
		return LoadCatalogFS(rootFS, "locales")
	}
	return NewCatalog(), nil
}

// VerifyCompleteness validates that every required locale exists, every key is present and non-empty across all
// locales, plural/scalar shapes match, and named {placeholder} sets are identical across locales.
func (c *Catalog) VerifyCompleteness(requiredLocales ...string) error {
	if c == nil {
		return errors.New("i18n: catalog is nil")
	}

	c.mu.RLock()
	defer c.mu.RUnlock()

	var errs []error
	for _, req := range requiredLocales {
		if _, ok := c.findLocaleKeyLocked(req); !ok {
			errs = append(errs, fmt.Errorf("i18n: required locale %q is missing from catalog", req))
		}
	}

	loaded := sortedKeys(c.locales)
	if len(loaded) == 0 {
		errs = append(errs, errors.New("i18n: catalog contains no locales"))
		return errors.Join(errs...)
	}

	allKeys := collectUnionKeys(c.locales)
	for _, key := range allKeys {
		errs = append(errs, verifyKeyAcrossLocales(c.locales, loaded, c.defaultLocale, key)...)
	}
	return errors.Join(errs...)
}

func cleanFSDir(dir string) string {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return "."
	}
	return path.Clean(trimmed)
}

func dirHasJSONFiles(fsys fs.FS, dir string) (bool, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".json") {
			return true, nil
		}
	}
	return false, nil
}

func loadLocaleEntry(cat *Catalog, fsys fs.FS, dir, fileName string) error {
	locale := strings.TrimSuffix(fileName, ".json")
	if _, err := language.Parse(locale); err != nil {
		return fmt.Errorf("i18n: invalid locale filename %q: %w", fileName, err)
	}

	fullPath := fileName
	if dir != "." {
		fullPath = path.Join(dir, fileName)
	}
	raw, err := fs.ReadFile(fsys, fullPath)
	if err != nil {
		return fmt.Errorf("i18n: read locale %q: %w", fullPath, err)
	}

	bundle, err := parseLocaleBundle(raw)
	if err != nil {
		return fmt.Errorf("i18n: parse locale %q: %w", fullPath, err)
	}
	if _, dup := cat.findLocaleKeyLocked(locale); dup {
		return fmt.Errorf("i18n: duplicate locale file for %q", locale)
	}
	cat.locales[locale] = bundle
	return nil
}

func parseLocaleBundle(raw []byte) (*localeBundle, error) {
	var top map[string]jsontext.Value
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, err
	}

	bundle := &localeBundle{
		messages: make(map[string]messageEntry),
	}
	if rawMeta, hasMeta := top[metaKeyName]; hasMeta {
		meta, err := parseLocaleMeta(rawMeta)
		if err != nil {
			return nil, err
		}
		bundle.meta = meta
		delete(top, metaKeyName)
	}
	if err := flattenMessages("", top, bundle.messages); err != nil {
		return nil, err
	}
	return bundle, nil
}

func parseLocaleMeta(raw jsontext.Value) (LocaleMeta, error) {
	var meta LocaleMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return LocaleMeta{}, fmt.Errorf("invalid %s: %w", metaKeyName, err)
	}
	meta.Dir = strings.ToLower(strings.TrimSpace(meta.Dir))
	if meta.Dir != "" && meta.Dir != DirLTR && meta.Dir != DirRTL {
		return LocaleMeta{}, fmt.Errorf("invalid %s.dir %q: expected %q or %q", metaKeyName, meta.Dir, DirLTR, DirRTL)
	}
	meta.FontFamily = strings.TrimSpace(meta.FontFamily)
	return meta, nil
}

func flattenMessages(prefix string, obj map[string]jsontext.Value, out map[string]messageEntry) error {
	for _, k := range sortedKeys(obj) {
		val := obj[k]
		fullKey := k
		if prefix != "" {
			fullKey = prefix + "." + k
		}
		if err := parseMessageValue(fullKey, val, out); err != nil {
			return err
		}
	}
	return nil
}

func parseMessageValue(fullKey string, raw jsontext.Value, out map[string]messageEntry) error {
	switch raw.Kind() {
	case '"':
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return fmt.Errorf("key %q: %w", fullKey, err)
		}
		if _, dup := out[fullKey]; dup {
			return fmt.Errorf("duplicate message key %q", fullKey)
		}
		out[fullKey] = messageEntry{scalar: s}
		return nil
	case '{':
		return parseObjectMessage(fullKey, raw, out)
	default:
		return fmt.Errorf("key %q: unsupported JSON value kind %q", fullKey, raw.Kind())
	}
}

func parseObjectMessage(fullKey string, raw jsontext.Value, out map[string]messageEntry) error {
	var sub map[string]jsontext.Value
	if err := json.Unmarshal(raw, &sub); err != nil {
		return fmt.Errorf("key %q: %w", fullKey, err)
	}
	if len(sub) == 0 {
		return fmt.Errorf("key %q: empty message object", fullKey)
	}
	if !allKeysArePluralForms(sub) {
		return flattenMessages(fullKey, sub, out)
	}
	return parsePluralEntry(fullKey, sub, out)
}

func parsePluralEntry(fullKey string, sub map[string]jsontext.Value, out map[string]messageEntry) error {
	if _, hasOther := sub[pluralFormOther]; !hasOther {
		return fmt.Errorf("plural key %q must define %q form", fullKey, pluralFormOther)
	}
	forms := make(map[string]string, len(sub))
	for _, formKey := range sortedKeys(sub) {
		rawForm := sub[formKey]
		if rawForm.Kind() != '"' {
			return fmt.Errorf("plural key %q form %q must be a string", fullKey, formKey)
		}
		var text string
		if err := json.Unmarshal(rawForm, &text); err != nil {
			return fmt.Errorf("plural key %q form %q: %w", fullKey, formKey, err)
		}
		forms[formKey] = text
	}
	if _, dup := out[fullKey]; dup {
		return fmt.Errorf("duplicate message key %q", fullKey)
	}
	out[fullKey] = messageEntry{isPlural: true, plural: forms}
	return nil
}

func allKeysArePluralForms(obj map[string]jsontext.Value) bool {
	for k := range obj {
		if _, ok := validPluralForms[k]; !ok {
			return false
		}
	}
	return true
}

func checkMergeConflicts(dst, src map[string]*localeBundle) error {
	for _, loc := range sortedKeys(src) {
		dstBundle, exists := dst[loc]
		if !exists {
			continue
		}
		srcBundle := src[loc]
		if err := checkMetaConflict(loc, dstBundle.meta, srcBundle.meta); err != nil {
			return err
		}
		for _, key := range sortedKeys(srcBundle.messages) {
			if _, dup := dstBundle.messages[key]; dup {
				return fmt.Errorf("i18n: duplicate catalog key %q in locale %q", key, loc)
			}
		}
	}
	return nil
}

func checkMetaConflict(locale string, dst, src LocaleMeta) error {
	if dst.Dir != "" && src.Dir != "" && dst.Dir != src.Dir {
		return fmt.Errorf("i18n: conflicting _meta.dir in locale %q (%q vs %q)", locale, dst.Dir, src.Dir)
	}
	if dst.FontFamily != "" && src.FontFamily != "" && dst.FontFamily != src.FontFamily {
		return fmt.Errorf("i18n: conflicting _meta.font_family in locale %q", locale)
	}
	return nil
}

func applyBundles(dst, src map[string]*localeBundle, overwriteMeta bool) {
	for _, loc := range sortedKeys(src) {
		srcBundle := src[loc]
		dstBundle, exists := dst[loc]
		if !exists {
			dstBundle = &localeBundle{messages: make(map[string]messageEntry, len(srcBundle.messages))}
			dst[loc] = dstBundle
		}
		mergeMeta(&dstBundle.meta, srcBundle.meta, overwriteMeta)
		for k, entry := range srcBundle.messages {
			dstBundle.messages[k] = cloneMessageEntry(entry)
		}
	}
}

func mergeMeta(dst *LocaleMeta, src LocaleMeta, overwrite bool) {
	if src.Dir != "" && (overwrite || dst.Dir == "") {
		dst.Dir = src.Dir
	}
	if src.FontFamily != "" && (overwrite || dst.FontFamily == "") {
		dst.FontFamily = src.FontFamily
	}
}

func cloneMessageEntry(entry messageEntry) messageEntry {
	if !entry.isPlural {
		return entry
	}
	return messageEntry{
		isPlural: true,
		plural:   maps.Clone(entry.plural),
	}
}

func extractPlaceholders(tmpl string) []string {
	if !strings.ContainsRune(tmpl, '{') {
		return nil
	}
	seen := make(map[string]struct{})
	for i := 0; i < len(tmpl); {
		relOpen := strings.IndexByte(tmpl[i:], '{')
		if relOpen < 0 {
			break
		}
		openIdx := i + relOpen
		name, endIdx, ok := scanPlaceholderAt(tmpl, openIdx)
		if ok {
			seen[name] = struct{}{}
			i = endIdx
			continue
		}
		i = openIdx + 1
	}
	return sortedKeys(seen)
}

func extractEntryPlaceholders(entry messageEntry) []string {
	if !entry.isPlural {
		return extractPlaceholders(entry.scalar)
	}
	seen := make(map[string]struct{})
	for _, text := range entry.plural {
		for _, name := range extractPlaceholders(text) {
			seen[name] = struct{}{}
		}
	}
	return sortedKeys(seen)
}

func collectUnionKeys(bundles map[string]*localeBundle) []string {
	union := make(map[string]struct{})
	for _, b := range bundles {
		for k := range b.messages {
			union[k] = struct{}{}
		}
	}
	return sortedKeys(union)
}

func verifyKeyAcrossLocales(bundles map[string]*localeBundle, locales []string, defaultLocale, key string) []error {
	refLocale, refEntry := selectReferenceEntry(bundles, locales, defaultLocale, key)
	refPlaceholders := extractEntryPlaceholders(refEntry)

	var errs []error
	for _, loc := range locales {
		entry, exists := bundles[loc].messages[key]
		if !exists {
			errs = append(errs, fmt.Errorf("i18n: locale %q missing key %q", loc, key))
			continue
		}
		errs = append(errs, verifyEntryValues(loc, key, entry)...)
		if entry.isPlural != refEntry.isPlural {
			errs = append(errs, fmt.Errorf(
				"i18n: locale %q key %q shape mismatch (plural=%v, expected plural=%v from %q)",
				loc, key, entry.isPlural, refEntry.isPlural, refLocale,
			))
			continue
		}
		gotPlaceholders := extractEntryPlaceholders(entry)
		if !slices.Equal(gotPlaceholders, refPlaceholders) {
			errs = append(errs, fmt.Errorf(
				"i18n: locale %q key %q placeholder mismatch: got %v, want %v (from %q)",
				loc, key, gotPlaceholders, refPlaceholders, refLocale,
			))
		}
	}
	return errs
}

func selectReferenceEntry(bundles map[string]*localeBundle, locales []string, defaultLocale, key string) (string, messageEntry) {
	if b, ok := bundles[defaultLocale]; ok {
		if entry, exists := b.messages[key]; exists {
			return defaultLocale, entry
		}
	}
	for _, loc := range locales {
		if entry, exists := bundles[loc].messages[key]; exists {
			return loc, entry
		}
	}
	return "", messageEntry{}
}

func verifyEntryValues(locale, key string, entry messageEntry) []error {
	if !entry.isPlural {
		if strings.TrimSpace(entry.scalar) == "" {
			return []error{fmt.Errorf("i18n: locale %q has empty value for key %q", locale, key)}
		}
		return nil
	}
	var errs []error
	if _, hasOther := entry.plural[pluralFormOther]; !hasOther {
		errs = append(errs, fmt.Errorf("i18n: locale %q plural key %q missing %q form", locale, key, pluralFormOther))
	}
	for _, form := range sortedKeys(entry.plural) {
		if strings.TrimSpace(entry.plural[form]) == "" {
			errs = append(errs, fmt.Errorf("i18n: locale %q plural key %q has empty %q form", locale, key, form))
		}
	}
	return errs
}
