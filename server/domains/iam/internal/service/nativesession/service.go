// Package nativesession implements PKCE-bound single-host daemon login ceremonies,
// short-lived audience-scoped ticket issuance, optimistic team switching, native session revocation,
// and same-transaction workspace link coordination.
package nativesession

import (
	"log/slog"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
)

var _ iamspi.NativeSessionLinkCoordinator = (*Service)(nil)

// Deps bundles the dependencies required by the native session service.
type Deps struct {
	Store            *store.Store
	Sessions         *shared.SessionHelper
	NativeRevoker    *shared.NativeRevocationCoordinator
	LinkCredChecker  iamspi.NativeLinkCredentialChecker
	Security         *shared.SecurityRecorder
	Rates            *shared.RateGuard
	Policy           *shared.Policy
	Logger           *slog.Logger
	Clock            shared.Clock
	CustomerSettings shared.CustomerSettings
	FedSettings      shared.FederationSettings
}

// Service orchestrates native daemon device login, ticket issuance, team switching,
// single-session revocation, and same-transaction workspace link coordination.
type Service struct {
	store            *store.Store
	sessions         *shared.SessionHelper
	nativeRevoker    *shared.NativeRevocationCoordinator
	linkCredChecker  iamspi.NativeLinkCredentialChecker
	security         *shared.SecurityRecorder
	rates            *shared.RateGuard
	policy           *shared.Policy
	logger           *slog.Logger
	clock            shared.Clock
	customerSettings shared.CustomerSettings
	fedSettings      shared.FederationSettings
}

// New constructs a native session Service.
func New(d Deps) *Service {
	logger := d.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	nativeRevoker := d.NativeRevoker
	if nativeRevoker == nil && d.Store != nil {
		nativeRevoker = shared.NewNativeRevocationCoordinator(d.Store, nil, nil, logger)
	}
	rates := d.Rates
	if rates == nil {
		rates = shared.NewRateGuard(nil, nil, shared.RateLimitSettings{})
	}
	return &Service{
		store:            d.Store,
		sessions:         d.Sessions,
		nativeRevoker:    nativeRevoker,
		linkCredChecker:  d.LinkCredChecker,
		security:         d.Security,
		rates:            rates,
		policy:           d.Policy,
		logger:           logger,
		clock:            d.Clock,
		customerSettings: d.CustomerSettings,
		fedSettings:      d.FedSettings,
	}
}
