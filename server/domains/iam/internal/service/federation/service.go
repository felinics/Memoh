// Package federation implements external OAuth/OIDC federation and RFC 8628 CLI device authorization grants.
package federation

import (
	"log/slog"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/factor"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/identity"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/i18n"
)

// Deps bundles the dependencies required by the federation service.
type Deps struct {
	Store                 *store.Store
	Ceremonies            *store.CeremonyStore
	Providers             *iamspi.IdentityProviderRegistry
	GoogleIDTokenVerifier iamspi.IDTokenVerifier
	FactorSvc             *factor.Service
	CredSvc               *credential.Service
	IdentitySvc           *identity.Service
	Sessions              *shared.SessionHelper
	Security              *shared.SecurityRecorder
	Mailer                *shared.OutboundMailer
	Rates                 *shared.RateGuard
	Policy                *shared.Policy
	Metrics               *metrics.Recorder
	Locale                *i18n.Matcher
	Logger                *slog.Logger
	Clock                 shared.Clock
	CustomerSettings      shared.CustomerSettings
	Settings              shared.FederationSettings
}

// Service orchestrates customer OAuth/OIDC login and linking and RFC 8628 CLI device authorization.
type Service struct {
	store                 *store.Store
	ceremonies            *store.CeremonyStore
	providers             *iamspi.IdentityProviderRegistry
	googleIDTokenVerifier iamspi.IDTokenVerifier
	factorSvc             *factor.Service
	credSvc               *credential.Service
	identitySvc           *identity.Service
	sessions              *shared.SessionHelper
	security              *shared.SecurityRecorder
	mailer                *shared.OutboundMailer
	rates                 *shared.RateGuard
	policy                *shared.Policy
	metrics               *metrics.Recorder
	locale                *i18n.Matcher
	logger                *slog.Logger
	clock                 shared.Clock
	customerSettings      shared.CustomerSettings
	settings              shared.FederationSettings
}

// New constructs a federation Service.
func New(d Deps) *Service {
	loc := d.Locale
	if loc == nil {
		loc = i18n.DefaultMatcher()
	}
	logger := d.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Service{
		store:                 d.Store,
		ceremonies:            d.Ceremonies,
		providers:             d.Providers,
		googleIDTokenVerifier: d.GoogleIDTokenVerifier,
		factorSvc:             d.FactorSvc,
		credSvc:               d.CredSvc,
		identitySvc:           d.IdentitySvc,
		sessions:              d.Sessions,
		security:              d.Security,
		mailer:                d.Mailer,
		rates:                 d.Rates,
		policy:                d.Policy,
		metrics:               d.Metrics,
		locale:                loc,
		logger:                logger,
		clock:                 d.Clock,
		customerSettings:      d.CustomerSettings,
		settings:              d.Settings,
	}
}
