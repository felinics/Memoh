package templates

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	texttemplate "text/template"

	"github.com/felinics/memoh/v2/server/domains/notifications/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/notifications/public"
	notifspi "github.com/felinics/memoh/v2/server/domains/notifications/spi"
	"github.com/felinics/memoh/v2/server/kernel/i18n"
)

const (
	embeddedAssetsDir  = "assets"
	embeddedLocalesDir = "locales"
	defaultAppName     = "Memoh"
)

var (
	//go:embed assets/*.tmpl
	embeddedAssets embed.FS

	//go:embed locales/*.json
	embeddedLocales embed.FS

	_ ports.InboxTemplateEngine = (*Engine)(nil)
)

type compiledInboxSet struct {
	title *texttemplate.Template
	body  *texttemplate.Template
}

// Options configures Engine locales, display app name, filesystem overrides, and SPI extensions.
type Options struct {
	SupportedLocales  []string
	DefaultLocale     string
	OverrideDir       string
	LocaleOverrideDir string
	AppName           string
	Matcher           *i18n.Matcher
	TemplatePacks     []notifspi.InboxTemplatePack
	ExtraTemplates    []notifspi.InboxTemplateSpec
}

// Engine compiles and renders pure plain-text personal inbox templates backed by
// kernel/i18n Catalogs and spi.InboxTemplateRegistry.
type Engine struct {
	matcher          *i18n.Matcher
	catalog          *i18n.Catalog
	compiledLocales  []string
	appName          string
	registry         *notifspi.InboxTemplateRegistry
	inboxByLocale    map[string]map[string]compiledInboxSet
	packSamples      map[string]any
	dynamicPackSpecs map[string]bool
}

// NewEngine loads embedded and extension i18n catalogs, compiles plain-text inbox templates,
// registers built-in and extension inbox template specs, and smoke-renders all registered templates.
func NewEngine(opts Options) (*Engine, error) {
	cat, err := loadMergedCatalog(opts.TemplatePacks, opts.LocaleOverrideDir)
	if err != nil {
		return nil, err
	}
	matcher, err := resolveMatcher(opts, cat)
	if err != nil {
		return nil, err
	}

	var overrideRoot *os.Root
	if trimmed := strings.TrimSpace(opts.OverrideDir); trimmed != "" {
		overrideRoot, err = os.OpenRoot(trimmed)
		if err != nil {
			return nil, fmt.Errorf("templates: open override_dir: %w", err)
		}
		defer func() { _ = overrideRoot.Close() }()
	}

	eng := newEmptyEngine(matcher, cat, opts.AppName)
	if err := eng.compileBuiltinAssets(overrideRoot); err != nil {
		return nil, err
	}
	if err := eng.compileTemplatePacks(overrideRoot, opts.TemplatePacks); err != nil {
		return nil, err
	}
	if err := eng.registerTemplates(opts.ExtraTemplates, opts.TemplatePacks); err != nil {
		return nil, err
	}
	if err := eng.smokeRenderAll(); err != nil {
		return nil, err
	}
	return eng, nil
}

// AllInboxTemplateIDs returns the built-in OSS write-time localized personal inbox template IDs.
func AllInboxTemplateIDs() []string {
	return []string{
		public.TemplateInboxSecurityAlertV1,
		public.TemplateInboxSystemNoticeV1,
	}
}

// AllLocales returns the built-in 4 canonical BCP 47 locales bundled in OSS message catalogs.
func AllLocales() []string {
	return []string{
		i18n.LocaleEnUS,
		i18n.LocaleZhCN,
		i18n.LocaleZhHK,
		i18n.LocaleJaJP,
	}
}

// Registry returns the backing open-set InboxTemplateRegistry.
func (e *Engine) Registry() *notifspi.InboxTemplateRegistry {
	return e.registry
}

// Catalog returns the merged i18n message catalog backing the engine.
func (e *Engine) Catalog() *i18n.Catalog {
	return e.catalog
}

// CompiledLocales returns a sorted defensive copy of all locales compiled in this engine.
func (e *Engine) CompiledLocales() []string {
	return slices.Clone(e.compiledLocales)
}

// NormalizeLocale negotiates raw locale tags onto the engine's configured canonical locales.
func (e *Engine) NormalizeLocale(locale string) string {
	return e.matcher.Normalize(locale)
}

// RenderInbox renders any registered personal inbox template via InboxTemplateRegistry for a negotiated locale.
func (e *Engine) RenderInbox(locale string, payload public.InboxTemplatePayload) (string, notifspi.RenderedInboxItem, error) {
	return e.renderForResolvedLocale(e.NormalizeLocale(locale), payload)
}

// RenderInboxFromJSON decodes persisted JSON object params and renders a registered inbox template
// for the negotiated locale at read time.
func (e *Engine) RenderInboxFromJSON(locale, templateID string, rawParams []byte) (string, notifspi.RenderedInboxItem, error) {
	loc := e.NormalizeLocale(locale)
	spec, ok := e.registry.Lookup(templateID)
	if !ok {
		return "", notifspi.RenderedInboxItem{}, fmt.Errorf("templates: unregistered inbox template %q", templateID)
	}
	out, err := spec.RenderFromJSON(loc, rawParams)
	if err != nil {
		return "", notifspi.RenderedInboxItem{}, err
	}
	validated, err := validateRenderedInbox(loc, spec.ID, out)
	if err != nil {
		return "", notifspi.RenderedInboxItem{}, err
	}
	return loc, validated, nil
}

// RenderInboxPreview renders any registered personal inbox template for any compiled catalog locale.
func (e *Engine) RenderInboxPreview(locale string, payload public.InboxTemplatePayload) (string, notifspi.RenderedInboxItem, error) {
	return e.renderForResolvedLocale(e.resolveCompiledLocale(locale), payload)
}

// RenderCompiledInbox executes a precompiled inbox asset set by locale and template ID.
func (e *Engine) RenderCompiledInbox(locale, templateID string, data map[string]any) (notifspi.RenderedInboxItem, error) {
	return e.executeInbox(e.resolveCompiledLocale(locale), templateID, data)
}

func (e *Engine) renderForResolvedLocale(loc string, payload public.InboxTemplatePayload) (string, notifspi.RenderedInboxItem, error) {
	if payload == nil {
		return "", notifspi.RenderedInboxItem{}, errors.New("templates: nil inbox payload")
	}
	spec, ok := e.registry.Lookup(payload.InboxTemplateID())
	if !ok {
		return "", notifspi.RenderedInboxItem{}, fmt.Errorf("templates: unregistered inbox template %q", payload.InboxTemplateID())
	}
	out, err := spec.Render(loc, payload)
	if err != nil {
		return "", notifspi.RenderedInboxItem{}, err
	}
	validated, err := validateRenderedInbox(loc, spec.ID, out)
	if err != nil {
		return "", notifspi.RenderedInboxItem{}, err
	}
	return loc, validated, nil
}

func (e *Engine) resolveCompiledLocale(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed != "" {
		if _, ok := e.inboxByLocale[trimmed]; ok {
			return trimmed
		}
		for loc := range e.inboxByLocale {
			if strings.EqualFold(loc, trimmed) {
				return loc
			}
		}
	}
	return e.NormalizeLocale(raw)
}

func (e *Engine) withBaseData(locale string, data map[string]any) map[string]any {
	meta := e.catalog.Meta(locale)
	merged := make(map[string]any, len(data)+3)
	maps.Copy(merged, data)
	merged["Locale"] = locale
	merged["Dir"] = meta.Dir
	merged["AppName"] = e.appName
	return merged
}

func (e *Engine) executeInbox(locale, templateID string, data map[string]any) (notifspi.RenderedInboxItem, error) {
	locMap, ok := e.inboxByLocale[locale]
	if !ok {
		return notifspi.RenderedInboxItem{}, fmt.Errorf("templates: unregistered locale %q", locale)
	}
	pair, ok := locMap[templateID]
	if !ok {
		return notifspi.RenderedInboxItem{}, fmt.Errorf("templates: unregistered inbox template %q for locale %q", templateID, locale)
	}
	merged := e.withBaseData(locale, data)

	var titleBuf bytes.Buffer
	if err := pair.title.Execute(&titleBuf, merged); err != nil {
		return notifspi.RenderedInboxItem{}, fmt.Errorf("templates: execute inbox title (%s, %s): %w", locale, templateID, err)
	}
	var bodyBuf bytes.Buffer
	if err := pair.body.Execute(&bodyBuf, merged); err != nil {
		return notifspi.RenderedInboxItem{}, fmt.Errorf("templates: execute inbox body (%s, %s): %w", locale, templateID, err)
	}
	return validateRenderedInbox(locale, templateID, notifspi.RenderedInboxItem{
		Title: titleBuf.String(),
		Body:  bodyBuf.String(),
	})
}

func newEmptyEngine(matcher *i18n.Matcher, cat *i18n.Catalog, rawAppName string) *Engine {
	appName := SanitizeLine(rawAppName)
	if appName == "" {
		appName = defaultAppName
	}
	compiled := unionLocales(matcher.SupportedLocales(), cat.Locales())
	byLocale := make(map[string]map[string]compiledInboxSet, len(compiled))
	for _, loc := range compiled {
		byLocale[loc] = make(map[string]compiledInboxSet)
	}
	reg, _ := notifspi.NewInboxTemplateRegistry()
	return &Engine{
		matcher:          matcher,
		catalog:          cat,
		compiledLocales:  compiled,
		appName:          appName,
		registry:         reg,
		inboxByLocale:    byLocale,
		packSamples:      make(map[string]any),
		dynamicPackSpecs: make(map[string]bool),
	}
}
