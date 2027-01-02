package site

import (
	"context"
	"maps"
	"slices"
	"strings"

	"go.opentelemetry.io/otel/metric"

	"github.com/felinics/memoh/v2/server/domains/site/internal/service"
	"github.com/felinics/memoh/v2/server/domains/site/internal/transport"
	sitepub "github.com/felinics/memoh/v2/server/domains/site/public"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

var (
	_ app.PublicMounter          = (*Module)(nil)
	_ app.Closer                 = (*Module)(nil)
	_ sitepub.MetaProvider       = (*Module)(nil)
	_ sitepub.CliCatalogProvider = (*Module)(nil)
)

// AdmissionState carries the three orthogonal customer signup admission booleans advertised by SiteService.
type AdmissionState struct {
	OpenSignup              bool
	WaitlistEnabled         bool
	AllowTenantInviteSignup bool
}

// Dependencies supplies optional runtime collaborators injected at composition time.
type Dependencies struct {
	// Features lists additional capability identifiers contributed by active modules (e.g. app.Container.SiteFeatures()).
	Features []string
	// Admission optionally overrides static Config admission switches dynamically per request.
	Admission func(context.Context) AdmissionState
	// NeedsInitialSetup dynamically reports whether a single-tenant deployment is awaiting initial owner setup.
	NeedsInitialSetup func(context.Context) (bool, error)
	// Captcha optionally resolves public client-side captcha providers and protected action names dynamically per request.
	Captcha func(context.Context) *sitepub.CaptchaConfig
	// CliCatalog optionally resolves the caller's authorized CLI command catalog dynamically per request.
	CliCatalog func(context.Context, sitepub.CliCatalogRequest) (sitepub.CliCatalogResponse, error)
	// MeterProvider optionally overrides the OpenTelemetry MeterProvider used for site discovery metrics.
	MeterProvider metric.MeterProvider
}

// Module is the thin composition facade for the site capability discovery domain.
type Module struct {
	svc     *service.Service
	handler *transport.Handler
}

// New constructs a standalone site Module, applying DefaultConfig fallbacks for omitted edition and locale fields.
// Empty AuthMethods are preserved verbatim and never fabricated.
func New(cfg Config, deps Dependencies) *Module {
	defaults := DefaultConfig()
	edition := strings.TrimSpace(cfg.Edition)
	if edition == "" {
		edition = defaults.Edition
	}
	defaultLocale := strings.TrimSpace(cfg.DefaultLocale)
	if defaultLocale == "" {
		defaultLocale = defaults.DefaultLocale
	}
	supportedLocales := cfg.SupportedLocales
	if len(supportedLocales) == 0 {
		supportedLocales = defaults.SupportedLocales
	}

	baseMeta := sitepub.Meta{
		Edition:          edition,
		Version:          cfg.Version,
		CellID:           cfg.CellID,
		DefaultLocale:    defaultLocale,
		SupportedLocales: supportedLocales,
		Capabilities: sitepub.Capabilities{
			OpenSignup:                cfg.OpenSignup,
			WaitlistEnabled:           cfg.WaitlistEnabled,
			AllowTenantInviteSignup:   cfg.AllowTenantInviteSignup,
			AuthMethods:               slices.Clone(cfg.AuthMethods),
			Features:                  cfg.Features,
			TenancyMode:               cfg.TenancyMode,
			RequireSignupConfirmation: cfg.RequireSignupConfirmation,
			RequiredLegalDocuments:    slices.Clone(cfg.RequiredLegalDocuments),
			OAuthProviderDisplayNames: maps.Clone(cfg.OAuthProviderDisplayNames),
			PrimaryAuthMethod:         cfg.PrimaryAuthMethod,
			WebAuthnRPID:              cfg.WebAuthnRPID,
		},
		ErrorTracking: cfg.ErrorTracking,
	}

	var resolveAdmission func(context.Context) service.AdmissionState
	if deps.Admission != nil {
		resolveAdmission = func(ctx context.Context) service.AdmissionState {
			return service.AdmissionState(deps.Admission(ctx))
		}
	}

	svc := service.NewService(baseMeta, service.Options{
		ExtraFeatures:     deps.Features,
		Admission:         resolveAdmission,
		NeedsInitialSetup: deps.NeedsInitialSetup,
		Captcha:           deps.Captcha,
		CliCatalog:        deps.CliCatalog,
		MeterProvider:     deps.MeterProvider,
	})
	return &Module{
		svc:     svc,
		handler: transport.NewHandler(svc),
	}
}

// RegisterPublic mounts SiteService onto the customer-facing ConnectRPC registrar and HTTP router.
func (m *Module) RegisterPublic(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	if m == nil || m.handler == nil {
		return
	}
	m.handler.RegisterPublic(reg, router)
}

// GetSiteMeta resolves the current public deployment capability metadata snapshot.
func (m *Module) GetSiteMeta(ctx context.Context) (sitepub.Meta, error) {
	if m == nil || m.svc == nil {
		return sitepub.Meta{}, nil
	}
	return m.svc.GetSiteMeta(ctx)
}

// GetCliCatalog resolves the caller's authorized CLI command catalog snapshot.
func (m *Module) GetCliCatalog(ctx context.Context, req sitepub.CliCatalogRequest) (sitepub.CliCatalogResponse, error) {
	if m == nil || m.svc == nil {
		return sitepub.CliCatalogResponse{}, apperr.New(
			apperr.KindDependency,
			"site.cli_catalog_unavailable",
			"CLI command catalog is unavailable",
		)
	}
	return m.svc.GetCliCatalog(ctx, req)
}

// Close satisfies app.Closer for uniform LIFO container shutdown.
func (m *Module) Close() error {
	return nil
}
