// Package factor implements passkey ceremonies, TOTP/recovery MFA, and step-up assurance.
package factor

import (
	"context"
	"log/slog"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/i18n"
)

// WebAuthnProvider isolates go-webauthn protocol handling behind a narrow consumer interface.
type WebAuthnProvider interface {
	BeginRegistration(user public.User, keys []domain.Passkey, browserSessionID *uuid.UUID) (optionsJSON string, stateJSON []byte, err error)
	FinishRegistration(user public.User, keys []domain.Passkey, stateJSON []byte, expectedBrowserSessionID *uuid.UUID, rawResponseJSON string) (domain.WebAuthnRegistrationResult, error)
	BeginDiscoverableLogin() (optionsJSON string, stateJSON []byte, err error)
	ParseAssertionRawID(rawResponseJSON string) ([]byte, error)
	FinishDiscoverableLogin(user public.User, keys []domain.Passkey, stateJSON []byte, rawResponseJSON string) (domain.WebAuthnAssertionResult, error)
	BeginUserLogin(user public.User, keys []domain.Passkey, browserSessionID *uuid.UUID) (optionsJSON string, stateJSON []byte, err error)
	FinishUserLogin(user public.User, keys []domain.Passkey, stateJSON []byte, expectedBrowserSessionID *uuid.UUID, rawResponseJSON string) (domain.WebAuthnAssertionResult, error)
}

// Deps bundles the dependencies required by the factor service.
type Deps struct {
	Store               *store.Store
	Ceremonies          *store.CeremonyStore
	ConsumeMFAChallenge func(ctx context.Context, ticketDigest []byte) (domain.MFAChallengeRecord, error)
	WebAuthn            WebAuthnProvider
	Sessions            *shared.SessionHelper
	Security            *shared.SecurityRecorder
	Mailer              *shared.OutboundMailer
	Rates               *shared.RateGuard
	Metrics             *metrics.Recorder
	Locale              *i18n.Matcher
	Logger              *slog.Logger
	Clock               shared.Clock
	Settings            shared.CustomerSettings
}

// Service orchestrates passkey ceremonies, TOTP/recovery MFA, step-up assurance, and deferred OAuth MFA links.
type Service struct {
	store               *store.Store
	ceremonies          *store.CeremonyStore
	consumeMFAChallenge func(ctx context.Context, ticketDigest []byte) (domain.MFAChallengeRecord, error)
	wa                  WebAuthnProvider
	sessions            *shared.SessionHelper
	security            *shared.SecurityRecorder
	mailer              *shared.OutboundMailer
	rates               *shared.RateGuard
	metrics             *metrics.Recorder
	locale              *i18n.Matcher
	logger              *slog.Logger
	clock               shared.Clock
	settings            shared.CustomerSettings
}

// New constructs a factor Service.
func New(d Deps) *Service {
	loc := d.Locale
	if loc == nil {
		loc = i18n.DefaultMatcher()
	}
	logger := d.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	consumeMFA := d.ConsumeMFAChallenge
	if consumeMFA == nil && d.Ceremonies != nil {
		consumeMFA = d.Ceremonies.ConsumeMFAChallenge
	}
	return &Service{
		store:               d.Store,
		ceremonies:          d.Ceremonies,
		consumeMFAChallenge: consumeMFA,
		wa:                  d.WebAuthn,
		sessions:            d.Sessions,
		security:            d.Security,
		mailer:              d.Mailer,
		rates:               d.Rates,
		metrics:             d.Metrics,
		locale:              loc,
		logger:              logger,
		clock:               d.Clock,
		settings:            d.Settings,
	}
}

func (s *Service) customerFactors(ctx context.Context, tx db.GlobalTx, id public.UserID) ([]domain.Passkey, store.TOTPFactor, error) {
	if s.store == nil {
		return nil, store.TOTPFactor{}, shared.NotConfigured("factor database ports")
	}
	keys, err := s.store.ListPasskeys(ctx, tx, id)
	if err != nil {
		return nil, store.TOTPFactor{}, err
	}
	factor, err := s.store.GetTOTPFactor(ctx, tx, id)
	return keys, factor, err
}

// passkeysUsable reports whether WebAuthn is configured, so enrolled passkeys participate in MFA and step-up.
func (s *Service) passkeysUsable() bool {
	return s.wa != nil
}

// hasStrongFactor reports whether keys (when WebAuthn is configured) or a verified TOTP factor
// can satisfy strong-factor MFA and step-up for the customer.
func (s *Service) hasStrongFactor(keys []domain.Passkey, factor store.TOTPFactor) bool {
	return (s.passkeysUsable() && len(keys) > 0) || factor.VerifiedAt != nil
}

// passkeyDisabled reports that the deployment intentionally leaves WebAuthn unconfigured.
func passkeyDisabled() error {
	return domain.AuthMethodDisabled("passkey authentication is disabled")
}

func (s *Service) recordProofFailureTx(
	ctx context.Context,
	tx db.GlobalTx,
	userID public.UserID,
	action, ipMasked, uaSummary string,
	now time.Time,
) error {
	return s.security.RecordEvent(ctx, tx, domain.AuthSecurityEvent{
		ID:               uuid.NewV7(),
		OccurredAt:       now,
		ActorType:        shared.SecurityActorCustomer,
		ActorID:          new(userID.UUID()),
		Action:           action,
		TargetType:       shared.AuditTargetUser,
		TargetID:         userID.String(),
		Outcome:          shared.SecurityOutcomeFailure,
		IPMasked:         ipMasked,
		UserAgentSummary: uaSummary,
	})
}

func (s *Service) recordProofFailure(
	ctx context.Context,
	userID public.UserID,
	action, ipMasked, uaSummary string,
) {
	if s.sessions == nil || !s.sessions.HasGlobalTx() || userID.IsZero() {
		return
	}
	_ = s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		return s.recordProofFailureTx(txCtx, tx, userID, action, ipMasked, uaSummary, s.clock.Now())
	})
}

// completePendingOAuthLinkTx inserts an OAuth auto-link deferred until after MFA passes
// and emits SecurityAlertOAuthLinked in the same transaction.
func (s *Service) completePendingOAuthLinkTx(
	ctx context.Context,
	tx db.GlobalTx,
	user public.User,
	pending *domain.PendingOAuthLinkRecord,
	now time.Time,
) error {
	if pending == nil || pending.UserID != user.ID || pending.Provider == "" || pending.Subject == "" {
		return nil
	}
	if s.store == nil {
		return shared.NotConfigured("oauth store")
	}
	if err := s.store.LockOAuthSubject(ctx, tx, pending.Provider, pending.Subject); err != nil {
		return err
	}
	existing, err := s.store.FindOAuthIdentity(ctx, tx, pending.Provider, pending.Subject)
	if err == nil {
		if existing.UserID != user.ID {
			return apperr.New(apperr.KindConflict, public.CodeOAuthAlreadyLinked, "identity is already linked")
		}
		return s.store.RecordOAuthUse(ctx, tx, existing.ID, user.ID, now)
	}
	if !shared.HasCode(err, public.CodeOAuthIdentityNotFound) {
		return err
	}
	link := store.OAuthIdentity{
		ID:            uuid.NewV7(),
		Provider:      pending.Provider,
		ProviderEmail: pending.ProviderEmail,
		UserID:        user.ID,
		Subject:       pending.Subject,
		EmailVerified: pending.EmailVerified && pending.ProviderEmail != "",
	}
	if err := s.store.CreateOAuthIdentity(ctx, tx, link); err != nil {
		return err
	}
	if err := s.store.RecordOAuthUse(ctx, tx, link.ID, user.ID, now); err != nil {
		return err
	}
	return s.security.EmitFactorAlert(
		ctx, tx, user, shared.AuditOAuthLink, shared.AuditTargetOAuthIdentity,
		public.FormatOAuthIdentityID(link.ID), public.SecurityAlertOAuthLinked, pending.Provider, "", now,
	)
}
