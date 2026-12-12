package spi

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"
)

// ErrInvalidInboxTemplatePack indicates an InboxTemplatePack lacks a valid Name,
// template/catalog filesystem, template identifiers, or startup smoke-render sample payloads.
var ErrInvalidInboxTemplatePack = errors.New("notifications spi: invalid inbox template pack")

// InboxTemplatePack packages embedded plain-text inbox template assets (<id>.title.tmpl and <id>.body.tmpl)
// and/or localized JSON i18n message catalogs contributed by an extension.
type InboxTemplatePack struct {
	// Name uniquely identifies the inbox template pack for diagnostics and merge deduplication.
	Name string
	// TemplatesFS contains embedded plain-text inbox templates (<id>.title.tmpl and <id>.body.tmpl).
	TemplatesFS fs.FS
	// TemplatesDir optionally selects a subdirectory within TemplatesFS (defaults to ".").
	TemplatesDir string
	// TemplateIDs lists versioned inbox template identifiers included in TemplatesFS.
	TemplateIDs []string
	// SamplePayloads supplies non-nil startup smoke-render sample payloads keyed by each declared TemplateID.
	SamplePayloads map[string]any
	// CatalogFS optionally supplies localized "<bcp47>.json" message bundles merged via i18n.Catalog.Merge.
	CatalogFS fs.FS
	// CatalogDir optionally selects a subdirectory within CatalogFS (defaults to "locales" or ".").
	CatalogDir string
}

// Extension aggregates optional service-provider hooks injected into the OSS personal inbox
// and 4NF preferences module by a composition root or external edition.
type Extension struct {
	// InboxTemplatePacks supplies additional embedded plain-text inbox template and i18n catalog bundles.
	InboxTemplatePacks []InboxTemplatePack
	// InboxTemplates registers open-set programmatic InboxTemplateSpecs in the inbox template registry.
	InboxTemplates []InboxTemplateSpec
	// ExtraCategories registers additional notification categories and opt-out policies.
	ExtraCategories []CategorySpec
	// ExtraChannels registers additional 4NF preference channels.
	ExtraChannels []PreferenceChannel
}

// Validate checks that p has a non-empty Name, at least one filesystem (TemplatesFS or CatalogFS),
// a TemplatesFS whenever TemplateIDs are declared, valid template IDs, and matching non-nil
// SamplePayloads without orphan keys.
func (p InboxTemplatePack) Validate() error {
	if strings.TrimSpace(p.Name) == "" {
		return fmt.Errorf("%w: empty pack name", ErrInvalidInboxTemplatePack)
	}
	if p.TemplatesFS == nil && p.CatalogFS == nil {
		return fmt.Errorf("%w: nil template and catalog FS for pack %q", ErrInvalidInboxTemplatePack, p.Name)
	}
	if len(p.TemplateIDs) > 0 && p.TemplatesFS == nil {
		return fmt.Errorf("%w: templates declared without TemplatesFS in pack %q", ErrInvalidInboxTemplatePack, p.Name)
	}
	declared := make(map[string]struct{}, len(p.TemplateIDs))
	for _, id := range p.TemplateIDs {
		if !ValidTemplateID(id) {
			return fmt.Errorf("%w: invalid inbox template ID %q in pack %q", ErrInvalidInboxTemplatePack, id, p.Name)
		}
		normID := strings.TrimSpace(id)
		declared[normID] = struct{}{}
	}
	for _, rawID := range p.TemplateIDs {
		normID := strings.TrimSpace(rawID)
		if p.SamplePayloads[normID] == nil {
			return fmt.Errorf("%w: missing sample payload for inbox template %q in pack %q", ErrInvalidInboxTemplatePack, normID, p.Name)
		}
	}
	for _, sampleID := range slices.Sorted(maps.Keys(p.SamplePayloads)) {
		if _, ok := declared[sampleID]; !ok {
			return fmt.Errorf("%w: unknown sample payload key %q in pack %q", ErrInvalidInboxTemplatePack, sampleID, p.Name)
		}
	}
	return nil
}

// MergeExtensions combines multiple notifications extensions in registration order.
func MergeExtensions(exts ...Extension) Extension {
	var out Extension
	for _, ext := range exts {
		out.InboxTemplatePacks = append(out.InboxTemplatePacks, ext.InboxTemplatePacks...)
		out.InboxTemplates = append(out.InboxTemplates, ext.InboxTemplates...)
		out.ExtraCategories = append(out.ExtraCategories, ext.ExtraCategories...)
		out.ExtraChannels = append(out.ExtraChannels, ext.ExtraChannels...)
	}
	return out
}
