package service

import (
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	sitepub "github.com/felinics/memoh/v2/server/domains/site/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	maxCliCatalogPathSegments   = 8
	maxCliCatalogClientSurfaces = 32
	maxCliCatalogTokenRunes     = 128
)

func normalizeMeta(in sitepub.Meta) sitepub.Meta {
	out := sitepub.Meta{
		Edition:          strings.TrimSpace(in.Edition),
		Version:          strings.TrimSpace(in.Version),
		CellID:           strings.TrimSpace(in.CellID),
		DefaultLocale:    strings.TrimSpace(in.DefaultLocale),
		SupportedLocales: dedupOrderedStrings(in.SupportedLocales),
		Capabilities: sitepub.Capabilities{
			OpenSignup:                in.Capabilities.OpenSignup,
			WaitlistEnabled:           in.Capabilities.WaitlistEnabled,
			AllowTenantInviteSignup:   in.Capabilities.AllowTenantInviteSignup,
			AuthMethods:               dedupOrderedStrings(in.Capabilities.AuthMethods),
			Features:                  dedupSortedStrings(in.Capabilities.Features),
			TenancyMode:               sitepub.TenancyMode(strings.TrimSpace(string(in.Capabilities.TenancyMode))),
			NeedsInitialSetup:         in.Capabilities.NeedsInitialSetup,
			RequireSignupConfirmation: in.Capabilities.RequireSignupConfirmation,
			RequiredLegalDocuments:    normalizeLegalDocuments(in.Capabilities.RequiredLegalDocuments),
			OAuthProviderDisplayNames: normalizeOAuthProviderDisplayNames(in.Capabilities.OAuthProviderDisplayNames),
			PrimaryAuthMethod:         strings.TrimSpace(in.Capabilities.PrimaryAuthMethod),
			WebAuthnRPID:              strings.TrimSpace(in.Capabilities.WebAuthnRPID),
		},
	}
	if in.ErrorTracking != nil {
		dsn := strings.TrimSpace(in.ErrorTracking.DSN)
		if dsn != "" {
			out.ErrorTracking = &sitepub.ErrorTrackingConfig{
				DSN:                     dsn,
				Environment:             strings.TrimSpace(in.ErrorTracking.Environment),
				Release:                 strings.TrimSpace(in.ErrorTracking.Release),
				SampleRate:              in.ErrorTracking.SampleRate,
				ReplaySessionSampleRate: in.ErrorTracking.ReplaySessionSampleRate,
				ReplayOnErrorSampleRate: in.ErrorTracking.ReplayOnErrorSampleRate,
				Tunnel:                  strings.TrimSpace(in.ErrorTracking.Tunnel),
			}
		}
	}
	out.Captcha = normalizeCaptchaConfig(in.Captcha)
	return out
}

func normalizeCaptchaConfig(in *sitepub.CaptchaConfig) *sitepub.CaptchaConfig {
	if in == nil || len(in.Providers) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in.Providers))
	providers := make([]sitepub.CaptchaProvider, 0, len(in.Providers))
	for _, p := range in.Providers {
		provider := strings.TrimSpace(p.Provider)
		siteKey := strings.TrimSpace(p.SiteKey)
		scriptOrigin := strings.TrimSpace(p.ScriptOrigin)
		if provider == "" || siteKey == "" {
			continue
		}
		if _, dup := seen[provider]; dup {
			continue
		}
		seen[provider] = struct{}{}
		providers = append(providers, sitepub.CaptchaProvider{
			Provider:     provider,
			SiteKey:      siteKey,
			ScriptOrigin: scriptOrigin,
		})
	}
	if len(providers) == 0 {
		return nil
	}
	return &sitepub.CaptchaConfig{
		Providers:           providers,
		ProtectedProcedures: normalizeProtectedProcedures(in.ProtectedProcedures),
	}
}

func mergeFeatures(base, extra []string) []string {
	combined := make([]string, 0, len(base)+len(extra))
	combined = append(combined, base...)
	combined = append(combined, extra...)
	return dedupSortedStrings(combined)
}

func cloneMeta(m sitepub.Meta) sitepub.Meta {
	cp := sitepub.Meta{
		Edition:          m.Edition,
		Version:          m.Version,
		CellID:           m.CellID,
		DefaultLocale:    m.DefaultLocale,
		SupportedLocales: slices.Clone(m.SupportedLocales),
		Capabilities: sitepub.Capabilities{
			OpenSignup:                m.Capabilities.OpenSignup,
			WaitlistEnabled:           m.Capabilities.WaitlistEnabled,
			AllowTenantInviteSignup:   m.Capabilities.AllowTenantInviteSignup,
			AuthMethods:               slices.Clone(m.Capabilities.AuthMethods),
			Features:                  slices.Clone(m.Capabilities.Features),
			TenancyMode:               m.Capabilities.TenancyMode,
			NeedsInitialSetup:         m.Capabilities.NeedsInitialSetup,
			RequireSignupConfirmation: m.Capabilities.RequireSignupConfirmation,
			RequiredLegalDocuments:    slices.Clone(m.Capabilities.RequiredLegalDocuments),
			OAuthProviderDisplayNames: maps.Clone(m.Capabilities.OAuthProviderDisplayNames),
			PrimaryAuthMethod:         m.Capabilities.PrimaryAuthMethod,
			WebAuthnRPID:              m.Capabilities.WebAuthnRPID,
		},
	}
	if m.ErrorTracking != nil {
		et := *m.ErrorTracking
		cp.ErrorTracking = &et
	}
	if m.Captcha != nil {
		cp.Captcha = &sitepub.CaptchaConfig{
			Providers:           slices.Clone(m.Captcha.Providers),
			ProtectedProcedures: maps.Clone(m.Captcha.ProtectedProcedures),
		}
	}
	return cp
}

func dedupOrderedStrings(vals []string) []string {
	if len(vals) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(vals))
	out := make([]string, 0, len(vals))
	for _, raw := range vals {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

func dedupSortedStrings(vals []string) []string {
	out := dedupOrderedStrings(vals)
	slices.Sort(out)
	return out
}

func normalizeLegalDocuments(docs []sitepub.LegalDocument) []sitepub.LegalDocument {
	if len(docs) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(docs))
	out := make([]sitepub.LegalDocument, 0, len(docs))
	for _, doc := range docs {
		docType := strings.TrimSpace(doc.Type)
		version := strings.TrimSpace(doc.Version)
		docURL := strings.TrimSpace(doc.URL)
		if docType == "" || version == "" || docURL == "" {
			continue
		}
		if _, dup := seen[docType]; dup {
			continue
		}
		seen[docType] = struct{}{}
		out = append(out, sitepub.LegalDocument{
			Type:    docType,
			Version: version,
			URL:     docURL,
		})
	}
	return out
}

func normalizeProtectedProcedures(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	var out map[string]string
	for _, rawProc := range slices.Sorted(maps.Keys(in)) {
		proc := strings.TrimSpace(rawProc)
		action := strings.TrimSpace(in[rawProc])
		if proc == "" || action == "" {
			continue
		}
		if out == nil {
			out = make(map[string]string, len(in))
		}
		out[proc] = action
	}
	return out
}

func normalizeOAuthProviderDisplayNames(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	var out map[string]string
	for _, rawKey := range slices.Sorted(maps.Keys(in)) {
		key := strings.ToLower(strings.TrimSpace(rawKey))
		label := strings.TrimSpace(in[rawKey])
		if key == "" || label == "" {
			continue
		}
		if out == nil {
			out = make(map[string]string, len(in))
		}
		out[key] = label
	}
	return out
}

func validateCliCatalogRequest(req sitepub.CliCatalogRequest) (sitepub.CliCatalogRequest, error) {
	v := apperr.NewValidator("site.invalid_cli_catalog_request", "invalid CLI catalog request")
	validateCliCatalogTokens(v, "path", req.Path, maxCliCatalogPathSegments)
	validateCliCatalogTokens(v, "client_surfaces", req.ClientSurfaces, maxCliCatalogClientSurfaces)
	if err := v.Err(); err != nil {
		return sitepub.CliCatalogRequest{}, err
	}
	return sitepub.CliCatalogRequest{
		Path:           slices.Clone(req.Path),
		ClientSurfaces: dedupOrderedStrings(req.ClientSurfaces),
	}, nil
}

func validateCliCatalogTokens(v *apperr.Validator, field string, tokens []string, maxItems int) {
	if len(tokens) > maxItems {
		v.AddWithParams(
			field,
			apperr.ViolationMaxItems,
			"too many items",
			map[string]string{"max": strconv.Itoa(maxItems)},
		)
		return
	}
	for _, token := range tokens {
		if strings.TrimSpace(token) == "" {
			v.Add(field, apperr.ViolationRequired, "value must not be empty")
			return
		}
		if !utf8.ValidString(token) || hasWhitespaceOrControl(token) {
			v.Add(field, apperr.ViolationInvalidCharacters, "value must not contain whitespace, control characters, or invalid UTF-8")
			return
		}
		if utf8.RuneCountInString(token) > maxCliCatalogTokenRunes {
			v.AddWithParams(
				field,
				apperr.ViolationMaxLength,
				"value exceeds maximum length",
				map[string]string{"max": strconv.Itoa(maxCliCatalogTokenRunes)},
			)
			return
		}
	}
}

func hasWhitespaceOrControl(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func cloneCliCatalogResponse(in sitepub.CliCatalogResponse) sitepub.CliCatalogResponse {
	if len(in.Entries) == 0 {
		return sitepub.CliCatalogResponse{}
	}
	entries := make([]sitepub.CliCatalogEntry, len(in.Entries))
	for i, e := range in.Entries {
		entries[i] = sitepub.CliCatalogEntry{
			Path:    slices.Clone(e.Path),
			Group:   e.Group,
			Kind:    e.Kind,
			Summary: e.Summary,
			Forms:   slices.Clone(e.Forms),
			Detail:  e.Detail,
		}
	}
	return sitepub.CliCatalogResponse{Entries: entries}
}
