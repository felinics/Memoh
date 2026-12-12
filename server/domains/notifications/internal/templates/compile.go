package templates

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	texttemplate "text/template"

	notifspi "github.com/felinics/memoh/v2/server/domains/notifications/spi"
	"github.com/felinics/memoh/v2/server/kernel/i18n"
)

func (e *Engine) compileBuiltinAssets(overrideRoot *os.Root) error {
	for _, loc := range e.compiledLocales {
		funcs := buildTemplateFuncs(e.catalog, loc)
		set, err := compileInboxSet(overrideRoot, embeddedAssets, embeddedAssetsDir, funcs, loc, AllInboxTemplateIDs())
		if err != nil {
			return err
		}
		maps.Copy(e.inboxByLocale[loc], set)
	}
	return nil
}

func (e *Engine) compileTemplatePacks(overrideRoot *os.Root, packs []notifspi.InboxTemplatePack) error {
	for _, pack := range packs {
		if pack.TemplatesFS == nil || len(pack.TemplateIDs) == 0 {
			continue
		}
		for _, loc := range e.compiledLocales {
			funcs := buildTemplateFuncs(e.catalog, loc)
			set, err := compileInboxSet(overrideRoot, pack.TemplatesFS, pack.TemplatesDir, funcs, loc, pack.TemplateIDs)
			if err != nil {
				return fmt.Errorf("templates: pack %q: %w", pack.Name, err)
			}
			maps.Copy(e.inboxByLocale[loc], set)
		}
	}
	return nil
}

func (e *Engine) registerTemplates(extra []notifspi.InboxTemplateSpec, packs []notifspi.InboxTemplatePack) error {
	for _, pack := range packs {
		for _, rawID := range pack.TemplateIDs {
			id := strings.TrimSpace(rawID)
			if sample := pack.SamplePayloads[id]; sample != nil {
				e.packSamples[id] = sample
			}
		}
	}
	if err := e.registerBuiltinSpecs(); err != nil {
		return err
	}
	for _, spec := range extra {
		if err := e.registry.Register(spec); err != nil {
			return fmt.Errorf("templates: register extra inbox template %q: %w", spec.ID, err)
		}
	}
	return e.registerPackFallbackSpecs(packs)
}

func (e *Engine) registerPackFallbackSpecs(packs []notifspi.InboxTemplatePack) error {
	for _, pack := range packs {
		for _, rawID := range pack.TemplateIDs {
			id := strings.TrimSpace(rawID)
			if _, exists := e.registry.Lookup(id); exists {
				continue
			}
			if err := e.registerDynamicPackSpec(id, e.packSamples[id]); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *Engine) registerDynamicPackSpec(id string, sample any) error {
	if err := e.registry.Register(notifspi.InboxTemplateSpec{
		ID:            id,
		SamplePayload: sample,
		Render: func(locale string, raw any) (notifspi.RenderedInboxItem, error) {
			data, err := toTemplateMap(raw)
			if err != nil {
				return notifspi.RenderedInboxItem{}, err
			}
			return e.executeInbox(e.resolveCompiledLocale(locale), id, data)
		},
	}); err != nil {
		return err
	}
	e.dynamicPackSpecs[id] = true
	return nil
}

func loadMergedCatalog(packs []notifspi.InboxTemplatePack, overrideDir string) (*i18n.Catalog, error) {
	cat, err := i18n.LoadCatalogFS(embeddedLocales, embeddedLocalesDir)
	if err != nil {
		return nil, fmt.Errorf("templates: load embedded locales: %w", err)
	}
	for _, pack := range packs {
		if err := pack.Validate(); err != nil {
			return nil, fmt.Errorf("templates: validate inbox template pack: %w", err)
		}
		if pack.CatalogFS == nil {
			continue
		}
		dir := resolvePackCatalogDir(pack.CatalogFS, pack.CatalogDir)
		packCat, err := i18n.LoadCatalogFS(pack.CatalogFS, dir)
		if err != nil {
			return nil, fmt.Errorf("templates: load catalog for pack %q: %w", pack.Name, err)
		}
		if err := cat.Merge(packCat); err != nil {
			return nil, fmt.Errorf("templates: merge catalog for pack %q: %w", pack.Name, err)
		}
	}
	if trimmed := strings.TrimSpace(overrideDir); trimmed != "" {
		overrideCat, err := i18n.LoadOverrideDir(trimmed)
		if err != nil {
			return nil, fmt.Errorf("templates: load locale_override_dir: %w", err)
		}
		cat.ApplyOverrides(overrideCat)
	}
	return cat, nil
}

func resolvePackCatalogDir(fsys fs.FS, explicit string) string {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return path.Clean(trimmed)
	}
	if info, err := fs.Stat(fsys, embeddedLocalesDir); err == nil && info.IsDir() {
		return embeddedLocalesDir
	}
	return "."
}

func resolveMatcher(opts Options, cat *i18n.Catalog) (*i18n.Matcher, error) {
	if opts.Matcher != nil {
		return opts.Matcher, nil
	}
	def := strings.TrimSpace(opts.DefaultLocale)
	if def == "" {
		def = i18n.LocaleEnUS
	}
	sup := opts.SupportedLocales
	if len(sup) == 0 {
		sup = cat.Locales()
	}
	if len(sup) == 0 {
		sup = AllLocales()
	}
	return i18n.NewMatcher(i18n.Config{
		DefaultLocale:    def,
		SupportedLocales: sup,
	})
}

func unionLocales(a, b []string) []string {
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, list := range [][]string{a, b} {
		for _, loc := range list {
			trimmed := strings.TrimSpace(loc)
			if trimmed == "" {
				continue
			}
			if _, ok := seen[trimmed]; !ok {
				seen[trimmed] = struct{}{}
				out = append(out, trimmed)
			}
		}
	}
	slices.Sort(out)
	return out
}

func compileInboxSet(
	overrideRoot *os.Root,
	assetFS fs.FS,
	templatesDir string,
	funcs texttemplate.FuncMap,
	loc string,
	ids []string,
) (map[string]compiledInboxSet, error) {
	sets := make(map[string]compiledInboxSet, len(ids))
	for _, rawID := range ids {
		tplID := strings.TrimSpace(rawID)
		titleTpl, err := parseTextTemplate(overrideRoot, assetFS, templatesDir, funcs, loc, tplID, "title")
		if err != nil {
			return nil, err
		}
		bodyTpl, err := parseTextTemplate(overrideRoot, assetFS, templatesDir, funcs, loc, tplID, "body")
		if err != nil {
			return nil, err
		}
		sets[tplID] = compiledInboxSet{title: titleTpl, body: bodyTpl}
	}
	return sets, nil
}

func parseTextTemplate(
	overrideRoot *os.Root,
	assetFS fs.FS,
	templatesDir string,
	funcs texttemplate.FuncMap,
	loc, tplID, ext string,
) (*texttemplate.Template, error) {
	raw, err := readTemplateAsset(overrideRoot, assetFS, templatesDir, loc, tplID, ext)
	if err != nil {
		return nil, err
	}
	name := fmt.Sprintf("%s/%s.%s.tmpl", loc, tplID, ext)
	tpl, err := texttemplate.New(name).Funcs(funcs).Option("missingkey=error").Parse(string(raw))
	if err != nil {
		return nil, fmt.Errorf("templates: parse %s: %w", name, err)
	}
	return tpl, nil
}

func readTemplateAsset(overrideRoot *os.Root, assetFS fs.FS, templatesDir, loc, tplID, ext string) ([]byte, error) {
	fileName := fmt.Sprintf("%s.%s.tmpl", tplID, ext)
	locRel := path.Join(loc, fileName)

	if overrideRoot != nil {
		for _, ovPath := range []string{locRel, fileName} {
			raw, err := overrideRoot.ReadFile(ovPath)
			if err == nil {
				return raw, nil
			}
			if !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("templates: read override %s: %w", ovPath, err)
			}
		}
	}

	for _, candidate := range templateAssetCandidates(templatesDir, locRel, fileName) {
		raw, err := fs.ReadFile(assetFS, candidate)
		if err == nil {
			return raw, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("templates: read %s: %w", candidate, err)
		}
	}
	return nil, fmt.Errorf("templates: asset %s not found: %w", fileName, fs.ErrNotExist)
}

func templateAssetCandidates(templatesDir, locRel, fileName string) []string {
	var out []string
	if trimmed := strings.TrimSpace(templatesDir); trimmed != "" {
		dir := path.Clean(trimmed)
		if dir != "." {
			out = append(out, path.Join(dir, locRel), path.Join(dir, fileName))
		}
	}
	return append(out, locRel, fileName)
}

func validateRenderedInbox(locale, templateID string, out notifspi.RenderedInboxItem) (notifspi.RenderedInboxItem, error) {
	title := SanitizeLine(out.Title)
	if title == "" {
		return notifspi.RenderedInboxItem{}, fmt.Errorf("templates: empty inbox title (%s, %s)", locale, templateID)
	}
	body := strings.TrimSpace(out.Body)
	if body == "" {
		return notifspi.RenderedInboxItem{}, fmt.Errorf("templates: empty inbox body (%s, %s)", locale, templateID)
	}
	return notifspi.RenderedInboxItem{Title: title, Body: body}, nil
}

func toTemplateMap(raw any) (map[string]any, error) {
	if m, ok := raw.(map[string]any); ok {
		cloned := make(map[string]any, len(m))
		maps.Copy(cloned, m)
		return cloned, nil
	}
	buf, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("templates: encode payload %T: %w", raw, err)
	}
	var m map[string]any
	if err := json.Unmarshal(buf, &m); err != nil {
		return nil, fmt.Errorf("templates: convert payload %T to map: %w", raw, err)
	}
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}
