// Package identity implements customer OTP authentication, local password login,
// profile management, browser sessions, email change, GDPR erasure, and operational cleanup.
package identity

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/factor"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/tenant"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/i18n"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

// Deps bundles the narrow dependencies required by the identity service.
type Deps struct {
	Tx               db.TenantTransactor
	GlobalRead       db.GlobalReader
	GlobalExec       db.GlobalExec
	Users            ports.UserCoreRepository
	LegalAcceptances ports.LegalAcceptanceRepository
	Passwords        ports.PasswordRepository
	InstanceState    ports.InstanceStateRepository
	Tenants          ports.TenantCoreRepository
	TenantMembers    ports.TenantMemberRepository
	SessionRepo      ports.SessionRepository
	OTP              ports.OTPRepository
	OAuth            ports.OAuthRepository
	Ceremonies       ports.CeremonyStore
	EmailChanges     ports.EmailChangeRepository
	Maintenance      ports.MaintenanceRepository
	Avatars          ports.AvatarStore
	Events           events.Publisher
	Jobs             jobs.Enqueuer
	SignupAdmission  iamspi.SignupAdmissionHook
	Middlewares      iamspi.TenantAdmissionMiddlewares
	TenantSvc        *tenant.Service
	FactorSvc        *factor.Service
	Sessions         *shared.SessionHelper
	Security         *shared.SecurityRecorder
	Mailer           *shared.OutboundMailer
	Rates            *shared.RateGuard
	Policy           *shared.Policy
	Metrics          *metrics.Recorder
	Locale           *i18n.Matcher
	CursorSealer     *pagination.Sealer
	Logger           *slog.Logger
	Clock            shared.Clock
	Settings         shared.CustomerSettings
}

// Service orchestrates customer OTP, local passwords, single-tenant bootstrap, profile, email change, sessions, erasure, and cleanup.
type Service struct {
	tx                  db.TenantTransactor
	globalRead          db.GlobalReader
	globalExec          db.GlobalExec
	users               ports.UserCoreRepository
	legalAcceptances    ports.LegalAcceptanceRepository
	passwords           ports.PasswordRepository
	instanceState       ports.InstanceStateRepository
	tenants             ports.TenantCoreRepository
	tenantMembers       ports.TenantMemberRepository
	sessionRepo         ports.SessionRepository
	otp                 ports.OTPRepository
	oauth               ports.OAuthRepository
	ceremonies          ports.CeremonyStore
	emailChanges        ports.EmailChangeRepository
	maintenance         ports.MaintenanceRepository
	avatars             ports.AvatarStore
	events              events.Publisher
	jobs                jobs.Enqueuer
	signupAdmission     iamspi.SignupAdmissionHook
	middlewares         iamspi.TenantAdmissionMiddlewares
	tenantSvc           *tenant.Service
	factorSvc           *factor.Service
	sessions            *shared.SessionHelper
	security            *shared.SecurityRecorder
	mailer              *shared.OutboundMailer
	rates               *shared.RateGuard
	policy              *shared.Policy
	metrics             *metrics.Recorder
	locale              *i18n.Matcher
	cursorSealer        *pagination.Sealer
	logger              *slog.Logger
	clock               shared.Clock
	settings            shared.CustomerSettings
	instanceInitialized atomic.Bool
	defaultTenantID     atomic.Pointer[uuid.UUID]
}

// New constructs an identity Service.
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
		tx:               d.Tx,
		globalRead:       d.GlobalRead,
		globalExec:       d.GlobalExec,
		users:            d.Users,
		legalAcceptances: d.LegalAcceptances,
		passwords:        d.Passwords,
		instanceState:    d.InstanceState,
		tenants:          d.Tenants,
		tenantMembers:    d.TenantMembers,
		sessionRepo:      d.SessionRepo,
		otp:              d.OTP,
		oauth:            d.OAuth,
		ceremonies:       d.Ceremonies,
		emailChanges:     d.EmailChanges,
		maintenance:      d.Maintenance,
		avatars:          d.Avatars,
		events:           d.Events,
		jobs:             d.Jobs,
		signupAdmission:  d.SignupAdmission,
		middlewares:      d.Middlewares,
		tenantSvc:        d.TenantSvc,
		factorSvc:        d.FactorSvc,
		sessions:         d.Sessions,
		security:         d.Security,
		mailer:           d.Mailer,
		rates:            d.Rates,
		policy:           d.Policy,
		metrics:          d.Metrics,
		locale:           loc,
		cursorSealer:     d.CursorSealer,
		logger:           logger,
		clock:            d.Clock,
		settings:         d.Settings,
	}
}

// PurgeExpiredOperationalStateBatch deletes one bounded batch of expired ephemeral IAM auth artifacts.
// Matches kernel/jobs.CleanupSpec.DeleteBatch for Type 2 periodic maintenance cleanup.
func (s *Service) PurgeExpiredOperationalStateBatch(ctx context.Context, now time.Time, limit int) (int64, error) {
	if s.maintenance == nil {
		return 0, shared.NotConfigured("maintenance repository")
	}
	if limit <= 0 {
		return 0, nil
	}
	batchLimit := clampInt32(limit)
	if s.globalExec != nil {
		return s.maintenance.PurgeExpiredOperationalStateBatch(ctx, s.globalExec, now.UTC(), batchLimit)
	}
	var deleted int64
	err := s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		var purgeErr error
		deleted, purgeErr = s.maintenance.PurgeExpiredOperationalStateBatch(txCtx, tx, now.UTC(), batchLimit)
		return purgeErr
	})
	return deleted, err
}

func (s *Service) readGlobal(ctx context.Context, fn func(context.Context, db.GlobalReader) error) error {
	if s.globalRead != nil {
		return fn(ctx, s.globalRead)
	}
	return s.sessions.WithinGlobalRead(ctx, fn)
}

func clampInt32(n int) int32 {
	const maxBatch = 100000
	if n > maxBatch {
		return maxBatch
	}
	// #nosec G115 -- n is bounded to [0, maxBatch], well within int32.
	return int32(n)
}
