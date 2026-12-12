package ports

import (
	"github.com/felinics/memoh/v2/server/domains/notifications/public"
	notifspi "github.com/felinics/memoh/v2/server/domains/notifications/spi"
)

// InboxTemplateEngine renders localized plain-text personal inbox templates via spi.InboxTemplateRegistry.
type InboxTemplateEngine interface {
	NormalizeLocale(locale string) string
	RenderInbox(locale string, payload public.InboxTemplatePayload) (resolvedLocale string, rendered notifspi.RenderedInboxItem, err error)
	RenderInboxFromJSON(locale, templateID string, rawParams []byte) (resolvedLocale string, rendered notifspi.RenderedInboxItem, err error)
}
