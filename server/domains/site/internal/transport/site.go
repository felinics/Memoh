package transport

import (
	"context"
	"maps"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"

	sitev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1/sitev1connect"
	"github.com/felinics/memoh/v2/server/domains/site/internal/service"
	sitepub "github.com/felinics/memoh/v2/server/domains/site/public"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

const servicePublicName = "SiteService"

var _ sitev1connect.SiteServiceHandler = (*Handler)(nil)

// Handler exposes SiteService over ConnectRPC on the customer-facing plane.
type Handler struct {
	svc *service.Service
}

// NewHandler constructs a SiteService ConnectRPC handler backed by svc.
func NewHandler(svc *service.Service) *Handler {
	return &Handler{svc: svc}
}

// RegisterPublic mounts memoh.site.v1.SiteService onto reg and router.
func (h *Handler) RegisterPublic(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	if reg == nil {
		return
	}
	sd := sitev1.File_memoh_site_v1_site_proto.Services().ByName(servicePublicName)
	reg.MountRouter(router, sd, func(srv *connect.Server) {
		sitev1connect.RegisterSiteServiceHandler(srv, h)
	})
}

// GetSiteMeta returns public deployment edition, build version, optional cell identifier, capabilities, locales, and error tracking config.
func (h *Handler) GetSiteMeta(
	ctx context.Context,
	_ *sitev1.GetSiteMetaRequest,
) (*sitev1.GetSiteMetaResponse, error) {
	meta, err := h.svc.GetSiteMeta(ctx)
	if err != nil {
		return nil, err
	}
	resp := &sitev1.GetSiteMetaResponse{
		Edition: meta.Edition,
		Version: meta.Version,
		CellId:  meta.CellID,
		Capabilities: &sitev1.SiteCapabilities{
			OpenSignup:                meta.Capabilities.OpenSignup,
			WaitlistEnabled:           meta.Capabilities.WaitlistEnabled,
			AllowTenantInviteSignup:   meta.Capabilities.AllowTenantInviteSignup,
			AuthMethods:               slices.Clone(meta.Capabilities.AuthMethods),
			Features:                  slices.Clone(meta.Capabilities.Features),
			TenancyMode:               toProtoTenancyMode(meta.Capabilities.TenancyMode),
			NeedsInitialSetup:         meta.Capabilities.NeedsInitialSetup,
			RequireSignupConfirmation: meta.Capabilities.RequireSignupConfirmation,
			RequiredLegalDocuments:    toProtoLegalDocuments(meta.Capabilities.RequiredLegalDocuments),
			OauthProviderDisplayNames: maps.Clone(meta.Capabilities.OAuthProviderDisplayNames),
			PrimaryAuthMethod:         meta.Capabilities.PrimaryAuthMethod,
			WebauthnRpId:              meta.Capabilities.WebAuthnRPID,
		},
		DefaultLocale:    meta.DefaultLocale,
		SupportedLocales: slices.Clone(meta.SupportedLocales),
	}
	if meta.ErrorTracking != nil && strings.TrimSpace(meta.ErrorTracking.DSN) != "" {
		resp.ErrorTracking = &sitev1.ErrorTrackingConfig{
			Dsn:                     meta.ErrorTracking.DSN,
			Environment:             meta.ErrorTracking.Environment,
			Release:                 meta.ErrorTracking.Release,
			SampleRate:              meta.ErrorTracking.SampleRate,
			ReplaySessionSampleRate: meta.ErrorTracking.ReplaySessionSampleRate,
			ReplayOnErrorSampleRate: meta.ErrorTracking.ReplayOnErrorSampleRate,
			Tunnel:                  meta.ErrorTracking.Tunnel,
		}
	}
	if meta.Captcha != nil && len(meta.Captcha.Providers) > 0 {
		resp.Captcha = toProtoCaptchaConfig(meta.Captcha)
	}
	return resp, nil
}

// GetCliCatalog returns the caller's authorized CLI command catalog for the active tenant.
func (h *Handler) GetCliCatalog(
	ctx context.Context,
	req *sitev1.GetCliCatalogRequest,
) (*sitev1.GetCliCatalogResponse, error) {
	res, err := h.svc.GetCliCatalog(ctx, sitepub.CliCatalogRequest{
		Path:           slices.Clone(req.GetPath()),
		ClientSurfaces: slices.Clone(req.GetClientSurfaces()),
	})
	if err != nil {
		return nil, err
	}
	return &sitev1.GetCliCatalogResponse{
		Entries: toProtoCliCatalogEntries(res.Entries),
	}, nil
}

func toProtoTenancyMode(mode sitepub.TenancyMode) sitev1.TenancyMode {
	switch mode {
	case sitepub.TenancyModeSingle:
		return sitev1.TenancyMode_TENANCY_MODE_SINGLE
	case sitepub.TenancyModeMulti:
		return sitev1.TenancyMode_TENANCY_MODE_MULTI
	default:
		return sitev1.TenancyMode_TENANCY_MODE_UNSPECIFIED
	}
}

func toProtoLegalDocuments(docs []sitepub.LegalDocument) []*sitev1.LegalDocument {
	if len(docs) == 0 {
		return nil
	}
	out := make([]*sitev1.LegalDocument, 0, len(docs))
	for _, doc := range docs {
		out = append(out, &sitev1.LegalDocument{
			Type:    doc.Type,
			Version: doc.Version,
			Url:     doc.URL,
		})
	}
	return out
}

func toProtoCaptchaConfig(cfg *sitepub.CaptchaConfig) *sitev1.CaptchaConfig {
	if cfg == nil || len(cfg.Providers) == 0 {
		return nil
	}
	providers := make([]*sitev1.CaptchaProvider, 0, len(cfg.Providers))
	for _, p := range cfg.Providers {
		providers = append(providers, &sitev1.CaptchaProvider{
			Provider:     p.Provider,
			SiteKey:      p.SiteKey,
			ScriptOrigin: p.ScriptOrigin,
		})
	}
	return &sitev1.CaptchaConfig{
		Providers:           providers,
		ProtectedProcedures: maps.Clone(cfg.ProtectedProcedures),
	}
}

func toProtoCliCatalogEntries(entries []sitepub.CliCatalogEntry) []*sitev1.CliCatalogEntry {
	if len(entries) == 0 {
		return nil
	}
	out := make([]*sitev1.CliCatalogEntry, 0, len(entries))
	for _, entry := range entries {
		out = append(out, &sitev1.CliCatalogEntry{
			Path:    slices.Clone(entry.Path),
			Group:   entry.Group,
			Kind:    toProtoCliCommandKind(entry.Kind),
			Summary: entry.Summary,
			Forms:   slices.Clone(entry.Forms),
			Detail:  entry.Detail,
		})
	}
	return out
}

func toProtoCliCommandKind(kind sitepub.CliCommandKind) sitev1.CliCommandKind {
	switch kind {
	case sitepub.CliCommandKindLeaf:
		return sitev1.CliCommandKind_CLI_COMMAND_KIND_LEAF
	case sitepub.CliCommandKindMCPServer:
		return sitev1.CliCommandKind_CLI_COMMAND_KIND_MCP_SERVER
	case sitepub.CliCommandKindMCPTool:
		return sitev1.CliCommandKind_CLI_COMMAND_KIND_MCP_TOOL
	default:
		return sitev1.CliCommandKind_CLI_COMMAND_KIND_UNSPECIFIED
	}
}
