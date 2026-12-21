package templates

import (
	"fmt"
	"strings"

	"github.com/felinics/memoh/v2/server/domains/notifications/public"
	notifspi "github.com/felinics/memoh/v2/server/domains/notifications/spi"
)

const (
	keyInboxSecurityAlertDetailDevice    = "inbox.security_alert.detail_device"
	keyInboxSecurityAlertDetailIP        = "inbox.security_alert.detail_ip"
	keyInboxSecurityAlertDetailSeparator = "inbox.security_alert.detail_separator"
)

var securityAlertSummaryKeys = map[public.SecurityAlertKind]string{
	public.SecurityAlertEmailChangeCollision:       "security_alert.summary.email_change_collision",
	public.SecurityAlertEmailChangeRequested:       "security_alert.summary.email_change_requested",
	public.SecurityAlertEmailChanged:               "security_alert.summary.email_changed",
	public.SecurityAlertOAuthLinked:                "security_alert.summary.oauth_linked",
	public.SecurityAlertOAuthUnlinked:              "security_alert.summary.oauth_unlinked",
	public.SecurityAlertPasskeyAdded:               "security_alert.summary.passkey_added",
	public.SecurityAlertPasskeyRemoved:             "security_alert.summary.passkey_removed",
	public.SecurityAlertTOTPEnabled:                "security_alert.summary.totp_enabled",
	public.SecurityAlertTOTPDisabled:               "security_alert.summary.totp_disabled",
	public.SecurityAlertRecoveryCodeUsed:           "security_alert.summary.recovery_code_used",
	public.SecurityAlertRecoveryCodeRegenerated:    "security_alert.summary.recovery_code_regenerated",
	public.SecurityAlertPasswordChanged:            "security_alert.summary.password_changed",
	public.SecurityAlertPasswordReset:              "security_alert.summary.password_reset",
	public.SecurityAlertPasskeyCloned:              "security_alert.summary.passkey_cloned",
	public.SecurityAlertMFAReset:                   "security_alert.summary.mfa_reset",
	public.SecurityAlertEmailAdminChanged:          "security_alert.summary.email_admin_changed",
	public.SecurityAlertTenantOwnershipTransferred: "security_alert.summary.tenant_ownership_transferred",
	public.SecurityAlertNewDeviceLogin:             "security_alert.summary.new_device_login",
}

func (e *Engine) registerBuiltinSpecs() error {
	specs := []notifspi.InboxTemplateSpec{
		e.specSecurityAlertInbox(),
		e.specSystemNoticeInbox(),
	}
	for _, spec := range specs {
		if err := e.registry.Register(spec); err != nil {
			return fmt.Errorf("templates: register builtin inbox spec %q: %w", spec.ID, err)
		}
	}
	return nil
}

func (e *Engine) specSecurityAlertInbox() notifspi.InboxTemplateSpec {
	return notifspi.InboxTemplateSpec{
		ID:         public.TemplateInboxSecurityAlertV1,
		DecodeJSON: notifspi.JSONDecoder[public.SecurityAlertInboxPayload](),
		SamplePayload: public.SecurityAlertInboxPayload{
			AlertKind:     public.SecurityAlertPasskeyAdded,
			OccurredAtUTC: "2026-12-01T05:00:00Z",
		},
		Render: func(locale string, raw any) (notifspi.RenderedInboxItem, error) {
			p, ok := unwrapTyped[public.SecurityAlertInboxPayload](raw)
			if !ok {
				return notifspi.RenderedInboxItem{}, fmt.Errorf("templates: expected SecurityAlertInboxPayload, got %T", raw)
			}
			loc := e.resolveCompiledLocale(locale)
			data, err := e.buildSecurityAlertData(loc, p)
			if err != nil {
				return notifspi.RenderedInboxItem{}, err
			}
			return e.executeInbox(loc, public.TemplateInboxSecurityAlertV1, data)
		},
	}
}

func (e *Engine) specSystemNoticeInbox() notifspi.InboxTemplateSpec {
	return notifspi.InboxTemplateSpec{
		ID:         public.TemplateInboxSystemNoticeV1,
		DecodeJSON: notifspi.JSONDecoder[public.SystemNoticeInboxPayload](),
		SamplePayload: public.SystemNoticeInboxPayload{
			Title: "System Update",
			Body:  "Maintenance completed.",
		},
		Render: func(locale string, raw any) (notifspi.RenderedInboxItem, error) {
			p, ok := unwrapTyped[public.SystemNoticeInboxPayload](raw)
			if !ok {
				return notifspi.RenderedInboxItem{}, fmt.Errorf("templates: expected SystemNoticeInboxPayload, got %T", raw)
			}
			return e.executeInbox(e.resolveCompiledLocale(locale), public.TemplateInboxSystemNoticeV1, map[string]any{
				"Title": SanitizeLine(p.Title),
				"Body":  strings.TrimSpace(p.Body),
			})
		},
	}
}

func (e *Engine) buildSecurityAlertData(locale string, p public.SecurityAlertInboxPayload) (map[string]any, error) {
	summaryKey, ok := securityAlertSummaryKeys[p.AlertKind]
	if !ok {
		return nil, fmt.Errorf("templates: unsupported security alert kind %q", p.AlertKind)
	}
	cleanProvider := DefangDisplayText(p.Provider)
	cleanTarget := SanitizeLine(p.NewEmailMasked)
	cleanDevice := DefangDisplayText(p.DeviceSummary)
	cleanIP := SanitizeLine(p.IPMasked)
	cleanOccurred := SanitizeLine(p.OccurredAtUTC)
	summary := e.catalog.T(
		locale,
		summaryKey,
		"provider", nonEmptyOrFallback(cleanProvider, "OAuth"),
		"new_email", nonEmptyOrFallback(cleanTarget, "***"),
	)
	return map[string]any{
		"AlertKind":      string(p.AlertKind),
		"Provider":       cleanProvider,
		"NewEmailMasked": cleanTarget,
		"DeviceSummary":  cleanDevice,
		"IPMasked":       cleanIP,
		"Details":        e.formatSecurityAlertDetails(locale, cleanDevice, cleanIP),
		"EventSummary":   summary,
		"OccurredAtUTC":  cleanOccurred,
	}, nil
}

func (e *Engine) formatSecurityAlertDetails(locale, device, ipMasked string) string {
	parts := make([]string, 0, 2)
	if device != "" {
		parts = append(parts, e.catalog.T(locale, keyInboxSecurityAlertDetailDevice, "device", device))
	}
	if ipMasked != "" {
		parts = append(parts, e.catalog.T(locale, keyInboxSecurityAlertDetailIP, "ip", ipMasked))
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, e.catalog.T(locale, keyInboxSecurityAlertDetailSeparator))
}

func (e *Engine) smokeRenderAll() error {
	for _, spec := range e.registry.List() {
		if err := e.smokeRenderSpec(spec); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) smokeRenderSpec(spec notifspi.InboxTemplateSpec) error {
	sample := spec.SamplePayload
	if sample == nil {
		sample = e.packSamples[spec.ID]
	}
	if sample == nil {
		return fmt.Errorf("templates: missing smoke-render sample payload for inbox template %q", spec.ID)
	}

	var rawJSON []byte
	checkJSONRoundTrip := e.dynamicPackSpecs[spec.ID] || spec.DecodeJSON != nil
	if checkJSONRoundTrip {
		var err error
		rawJSON, err = notifspi.MarshalInboxParams(sample)
		if err != nil {
			return fmt.Errorf("templates: smoke marshal params (%s): %w", spec.ID, err)
		}
	}

	for _, loc := range e.compiledLocales {
		out, err := spec.Render(loc, sample)
		if err != nil {
			return fmt.Errorf("templates: smoke render (%s, %s): %w", loc, spec.ID, err)
		}
		if err := verifySmokeInboxOutput(loc, spec.ID, out); err != nil {
			return err
		}
		if checkJSONRoundTrip {
			reOut, err := spec.RenderFromJSON(loc, rawJSON)
			if err != nil {
				return fmt.Errorf("templates: smoke render-from-json (%s, %s): %w", loc, spec.ID, err)
			}
			if err := verifySmokeInboxOutput(loc, spec.ID, reOut); err != nil {
				return err
			}
		}
	}
	return nil
}

func verifySmokeInboxOutput(loc, templateID string, raw notifspi.RenderedInboxItem) error {
	out, err := validateRenderedInbox(loc, templateID, raw)
	if err != nil {
		return fmt.Errorf("templates: smoke render (%s, %s): %w", loc, templateID, err)
	}
	if strings.Contains(out.Title, "<no value>") || strings.Contains(out.Body, "<no value>") {
		return fmt.Errorf("templates: smoke render produced <no value> placeholder (%s, %s)", loc, templateID)
	}
	return nil
}

func unwrapTyped[T any](raw any) (T, bool) {
	if v, ok := raw.(T); ok {
		return v, true
	}
	if ptr, ok := raw.(*T); ok && ptr != nil {
		return *ptr, true
	}
	var zero T
	return zero, false
}

func nonEmptyOrFallback(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return v
}
