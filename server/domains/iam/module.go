package iam

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	iamjobs "github.com/felinics/memoh/v2/server/domains/iam/internal/jobs"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/directory"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/factor"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/federation"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/identity"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/team"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/webauthn"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/config"
	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/i18n"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

var (
	_ app.PublicMounter           = (*Module)(nil)
	_ app.InternalMounter         = (*Module)(nil)
	_ app.WorkerRegistrar         = (*Module)(nil)
	_ app.FlagRegistrar           = (*Module)(nil)
	_ app.FeatureProvider         = (*Module)(nil)
	_ public.TeamReader           = (*Module)(nil)
	_ public.DirectoryReader      = (*Module)(nil)
	_ public.EmailDirectoryReader = (*Module)(nil)
	_ public.LifecycleReader      = (*Module)(nil)
)

type resolvedInfra struct {
	teamTx     db.TeamTransactor
	globalTx   db.GlobalTransactor
	globalRead db.GlobalReader
	globalExec db.GlobalExec
	sysReader  db.SystemReadRunner
	limiter    redis.RateLimiter
	negCache   NegativeCache
}

type serviceWiringDeps struct {
	cfg          Config
	deps         Dependencies
	infra        resolvedInfra
	repos        ports.Repositories
	metrics      *metrics.Recorder
	policy       *shared.Policy
	custSettings shared.CustomerSettings
	fedSettings  shared.FederationSettings
	rates        *shared.RateGuard
	mailer       *shared.OutboundMailer
	security     *shared.SecurityRecorder
	sessions     *shared.SessionHelper
	providers    *iamspi.IdentityProviderRegistry
	clock        shared.Clock
}

type wiredServices struct {
	team       *team.Service
	factor     *factor.Service
	credential *credential.Service
	identity   *identity.Service
	federation *federation.Service
	directory  *directory.Service
}

// NegativeCache is a minimal short-lived negative-lookup cache for shedding invalid-credential DB traffic.
type NegativeCache = public.NegativeCache

// Dependencies supplies explicit runtime collaborators for constructing the IAM module.
type Dependencies struct {
	// Pool is the tenant-scoped runtime PostgreSQL connection pool (role_app_tenant).
	Pool *db.Pool
	// SystemReader executes cross-tenant read-only queries under role_system_ro for background consumers.
	// Must be backed by a worker pool holding role_system_ro; nil leaves role_system_ro reads disabled.
	SystemReader db.SystemReadRunner
	// GlobalReader optionally supplies a cross-tenant read-only PostgreSQL handle when SystemReader is nil.
	GlobalReader db.GlobalReader
	// Events publishes transactional CloudEvents (both tenant-scoped and global) inside any write transaction.
	Events events.Publisher
	// Jobs enqueues transactional River background jobs via kernel/jobs.
	Jobs jobs.Enqueuer
	// Flags evaluates runtime feature flags (such as emergency kill switches).
	Flags flags.Evaluator
	// Redis supplies shared Redis connectivity for rate limiting, negative caching, and deferred OAuth MFA links.
	Redis *redis.Client
	// Limiter optionally overrides the Redis-backed rate limiter for public and auth-action buckets.
	Limiter redis.RateLimiter
	// NegativeCache optionally overrides the default in-process negative cache for invalid credential lookups.
	NegativeCache NegativeCache
	// LocaleMatcher resolves BCP-47 locales for transactional mail and user onboarding.
	LocaleMatcher *i18n.Matcher
	// CursorSealer seals and verifies AEAD-authenticated keyset pagination tokens.
	CursorSealer *pagination.Sealer
	// MeterProvider optionally overrides the OpenTelemetry MeterProvider used for IAM metrics.
	MeterProvider metric.MeterProvider
	// TracerProvider optionally overrides the OpenTelemetry TracerProvider used for IAM spans.
	TracerProvider trace.TracerProvider
	// Logger optionally supplies a structured logger for IAM diagnostics and security warnings.
	Logger *slog.Logger
	// Now optionally overrides the UTC clock (defaults to time.Now().UTC()).
	Now func() time.Time
	// Extension injects SPI team admission middlewares, signup admission hook, extra identity providers,
	// permission contributors, and outbound transactional mailer.
	Extension iamspi.Extension
}

// Module wires IAM persistence, orthogonal domain services, metrics, workers, and ConnectRPC transport.
type Module struct {
	tenancyMode               public.TenancyMode
	admissionPolicy           public.AdmissionPolicy
	requireSignupConfirmation bool
	requiredLegalDocuments    []public.LegalDocument
	signupAdmission           iamspi.SignupAdmissionHook
	emailOTPEnabled           bool
	localPasswordEnabled      bool
	webAuthnEnabled           bool
	totpEnabled               bool
	clock                     shared.Clock
	policy                    *shared.Policy
	providers                 *iamspi.IdentityProviderRegistry
	teamSvc                   *team.Service
	credSvc                   *credential.Service
	identitySvc               *identity.Service
	federationSvc             *federation.Service
	directorySvc              *directory.Service
	handlers                  *transport.Handlers
	jobOpts                   iamjobs.Options
}

// New constructs IAM with explicit dependencies and an orthogonal, acyclic service graph (Rules A–G).
func New(cfg Config, deps Dependencies) *Module {
	cfg = cfg.withOperationalDefaults().withFederationDefaults()
	infra := resolveInfra(deps)
	repos := store.New().Repositories()
	clock := shared.NewClock(deps.Now)
	rec := metrics.New(deps.MeterProvider, deps.Logger)
	policy := shared.NewPolicy(deps.Extension.PermissionContributors, strings.TrimSpace(cfg.CredentialEnvironment))
	custSettings, rateSettings := buildSettings(cfg)
	rates := shared.NewRateGuard(infra.limiter, rec, rateSettings)
	mailer := shared.NewOutboundMailer(deps.Extension.Mailer, deps.Jobs, deps.Logger)
	security := shared.NewSecurityRecorder(repos.SecurityEvents, deps.Events, deps.LocaleMatcher, rec, clock)
	sessions := shared.NewSessionHelper(infra.globalTx, repos, security, mailer, rates, clock, custSettings)
	providers, fedSettings, transportOpts := buildFederationWiring(
		cfg, deps.Extension.IdentityProviders, deps.MeterProvider, deps.TracerProvider, deps.Logger, deps.Now,
	)
	sessions.AttachIdentityProviders(providers)
	emailOTPEnabled := mailer.CanEnqueue() && !cfg.OTPPepper.IsEmpty()
	transportOpts.EmailChangeEnabled = emailOTPEnabled
	transportOpts.Now = clock.Now
	if deps.Extension.SignupAdmission != nil {
		transportOpts.RestrictedSignupPath = deps.Extension.SignupAdmission.RestrictedSignupRedirectPath(cfg.Routes.LoginPath)
	}

	svcs := wireServices(serviceWiringDeps{
		cfg: cfg, deps: deps, infra: infra, repos: repos, metrics: rec, policy: policy,
		custSettings: custSettings, fedSettings: fedSettings, rates: rates, mailer: mailer,
		security: security, sessions: sessions, providers: providers, clock: clock,
	})
	handlers := transport.New(transport.Services{
		AuthIdentity: svcs.identity, AuthFactor: svcs.factor, AuthFederation: svcs.federation,
		AccountIdentity: svcs.identity, AccountFactor: svcs.factor, AccountFederation: svcs.federation,
		Team: svcs.team, Credential: svcs.credential,
		Authz: svcs.credential, Providers: providers,
	}, transportOpts)

	return &Module{
		tenancyMode:               cfg.Tenancy.Mode,
		admissionPolicy:           cfg.Admission.Policy(),
		requireSignupConfirmation: cfg.Signup.RequireSignupConfirmation,
		requiredLegalDocuments:    cfg.Signup.LegalDocuments(),
		signupAdmission:           deps.Extension.SignupAdmission,
		emailOTPEnabled:           emailOTPEnabled,
		localPasswordEnabled:      cfg.LocalPassword.Enabled,
		webAuthnEnabled:           cfg.WebAuthn.Enabled(),
		totpEnabled:               custSettings.TOTPKeyring != nil,
		clock:                     clock,
		policy:                    policy,
		providers:                 providers,
		teamSvc:                   svcs.team,
		credSvc:                   svcs.credential,
		identitySvc:               svcs.identity,
		federationSvc:             svcs.federation,
		directorySvc:              svcs.directory,
		handlers:                  handlers,
		jobOpts: iamjobs.Options{
			Enqueuer:        deps.Jobs,
			CleanupInterval: cfg.CleanupInterval,
			CleanupTimeout:  cfg.CleanupTimeout,
			Now:             deps.Now,
		},
	}
}

func resolveInfra(deps Dependencies) resolvedInfra {
	out := resolvedInfra{
		sysReader: deps.SystemReader,
		limiter:   deps.Limiter,
		negCache:  deps.NegativeCache,
	}
	if deps.Pool != nil {
		out.teamTx = deps.Pool
		out.globalTx = deps.Pool
		out.globalRead = deps.Pool
		out.globalExec = deps.Pool
	}
	if out.limiter == nil && deps.Redis != nil && deps.Redis.Raw() != nil {
		out.limiter = redis.NewRateLimiter(deps.Redis)
	}
	if out.negCache == nil {
		out.negCache = store.NewLocalNegativeCache()
	}
	return out
}

func wireServices(w serviceWiringDeps) wiredServices {
	wa := initWebAuthn(w.cfg.WebAuthn, w.cfg.FactorChallengeTTLMinutes)
	ephemeral := redis.NewEphemeralStore(w.deps.Redis, redis.WithEphemeralClock(w.clock.Now))
	ceremonies := store.NewCeremonyStore(ephemeral, w.clock.Now)

	teamSvc := team.New(team.Deps{
		Tx: w.infra.teamTx, SystemReader: w.infra.sysReader, GlobalReader: w.deps.GlobalReader,
		Users: w.repos.Users, Teams: w.repos.Teams, TeamMembers: w.repos.TeamMembers, TeamPurge: w.repos.TeamPurge, Invitations: w.repos.Invitations,
		SignupAdmission: w.deps.Extension.SignupAdmission, Events: w.deps.Events, Jobs: w.deps.Jobs, Flags: w.deps.Flags, Mailer: w.mailer,
		Middlewares: w.deps.Extension.TeamMiddlewares, Sessions: w.sessions, Security: w.security,
		Rates: w.rates, Policy: w.policy, Metrics: w.metrics, Locale: w.deps.LocaleMatcher, CursorSealer: w.deps.CursorSealer,
		Logger: w.deps.Logger, Clock: w.clock, Settings: w.custSettings,
	})
	factorSvc := factor.New(factor.Deps{
		Passkeys: w.repos.Passkeys, MFA: w.repos.MFA, Passwords: w.repos.Passwords, SessionRepo: w.repos.Sessions,
		OTP: w.repos.OTP, OAuth: w.repos.OAuth, Ceremonies: ceremonies,
		WebAuthn: wa, Sessions: w.sessions, Security: w.security,
		Mailer: w.mailer, Rates: w.rates, Metrics: w.metrics, Locale: w.deps.LocaleMatcher, Logger: w.deps.Logger, Clock: w.clock, Settings: w.custSettings,
	})
	credSvc := credential.New(credential.Deps{
		Tx: w.infra.teamTx, GlobalTx: w.infra.globalTx, GlobalRead: w.infra.globalRead, GlobalExec: w.infra.globalExec,
		Teams: w.repos.Teams, TeamMembers: w.repos.TeamMembers,
		SessionRepo: w.repos.Sessions, TeamAPIKeys: w.repos.TeamAPIKeys, PATs: w.repos.PATs, NegCache: w.infra.negCache,
		Sessions: w.sessions, Security: w.security, Policy: w.policy, Metrics: w.metrics, CursorSealer: w.deps.CursorSealer,
		Logger: w.deps.Logger, Clock: w.clock, Settings: w.custSettings,
	})
	identitySvc := identity.New(identity.Deps{
		Tx: w.infra.teamTx, GlobalRead: w.infra.globalRead, GlobalExec: w.infra.globalExec,
		Users: w.repos.Users, LegalAcceptances: w.repos.LegalAcceptances, Passwords: w.repos.Passwords, InstanceState: w.repos.InstanceState,
		Teams: w.repos.Teams, TeamMembers: w.repos.TeamMembers,
		SessionRepo: w.repos.Sessions, OTP: w.repos.OTP, OAuth: w.repos.OAuth, Ceremonies: ceremonies,
		EmailChanges: w.repos.EmailChanges, Maintenance: w.repos.Maintenance,
		Events: w.deps.Events, SignupAdmission: w.deps.Extension.SignupAdmission, Middlewares: w.deps.Extension.TeamMiddlewares,
		TeamSvc: teamSvc, FactorSvc: factorSvc, Sessions: w.sessions, Security: w.security,
		Mailer: w.mailer, Rates: w.rates, Policy: w.policy, Metrics: w.metrics, Locale: w.deps.LocaleMatcher, CursorSealer: w.deps.CursorSealer,
		Logger: w.deps.Logger, Clock: w.clock, Settings: w.custSettings,
	})
	fedSvc := federation.New(federation.Deps{
		Users: w.repos.Users, Teams: w.repos.Teams, TeamMembers: w.repos.TeamMembers,
		OAuth: w.repos.OAuth, DeviceAuth: w.repos.DeviceAuth, Ceremonies: ceremonies,
		Providers: w.providers, FactorSvc: factorSvc, CredSvc: credSvc, IdentitySvc: identitySvc,
		Sessions: w.sessions, Security: w.security, Mailer: w.mailer, Rates: w.rates, Policy: w.policy, Metrics: w.metrics,
		Locale: w.deps.LocaleMatcher, Logger: w.deps.Logger, Clock: w.clock, CustomerSettings: w.custSettings, Settings: w.fedSettings,
	})
	dirSvc := directory.New(directory.Deps{
		SystemReader: w.infra.sysReader, GlobalReader: w.deps.GlobalReader, GlobalTx: w.infra.globalTx,
		Users: w.repos.Users, Teams: w.repos.Teams, TeamMembers: w.repos.TeamMembers,
		TeamAPIKeys: w.repos.TeamAPIKeys, PATs: w.repos.PATs, DeviceAuth: w.repos.DeviceAuth,
		SessionRepo: w.repos.Sessions, Passkeys: w.repos.Passkeys, MFA: w.repos.MFA,
		EmailChanges: w.repos.EmailChanges, OTP: w.repos.OTP, InstanceState: w.repos.InstanceState,
		Events: w.deps.Events, Mailer: w.mailer, Locale: w.deps.LocaleMatcher, TenancyMode: w.cfg.Tenancy.Mode,
		NegCache: w.infra.negCache, Security: w.security,
	})
	return wiredServices{
		team: teamSvc, factor: factorSvc, credential: credSvc,
		identity: identitySvc, federation: fedSvc, directory: dirSvc,
	}
}

func initWebAuthn(cfg WebAuthnConfig, challengeTTLMinutes int) ports.WebAuthnProvider {
	// Surface non-empty invalid relying-party configuration immediately at startup; empty config leaves passkeys disabled.
	if !cfg.enabled() {
		return nil
	}
	wa, err := webauthn.New(webauthn.Config{
		RPID:             cfg.RPID,
		RPDisplayName:    cfg.RPDisplayName,
		RPOrigins:        cfg.RPOrigins,
		ChallengeTimeout: time.Duration(challengeTTLMinutes) * time.Minute,
		AllowLegacyES256: cfg.allowLegacyES256(),
	})
	if err != nil {
		panic(fmt.Sprintf("iam: invalid webauthn config: %v", err))
	}
	return wa
}

func buildSettings(cfg Config) (shared.CustomerSettings, shared.RateLimitSettings) {
	cust := shared.CustomerSettings{
		PublicBaseURL:             cfg.PublicBaseURL,
		TenancyMode:               cfg.Tenancy.Mode,
		SingleTenantTeamName:      cfg.Tenancy.SingleTenant.DefaultTeamName,
		SingleTenantTeamSlug:      cfg.Tenancy.SingleTenant.DefaultTeamSlug,
		Admission:                 cfg.Admission.Policy(),
		RequireSignupConfirmation: cfg.Signup.RequireSignupConfirmation,
		RequiredLegalDocuments:    cfg.Signup.LegalDocuments(),
		SignupTicketTTL:           time.Duration(cfg.SignupTicketTTLMinutes) * time.Minute,
		SignupCompletePath:        cfg.Routes.SignupCompletePath,
		LocalPasswordEnabled:      cfg.LocalPassword.Enabled,
		WebAuthnEnabled:           cfg.WebAuthn.Enabled(),
		PasswordMinLength:         cfg.LocalPassword.MinLength,
		PasswordMaxLength:         cfg.LocalPassword.MaxLength,
		OTPPepper:                 cfg.OTPPepper,
		OTPTTL:                    time.Duration(cfg.OTPTTLMinutes) * time.Minute,
		OTPMaxAttempts:            cfg.OTPMaxAttempts,
		SessionTTL:                time.Duration(cfg.SessionTTLHours) * time.Hour,
		TeamDeletionGrace:         time.Duration(cfg.TeamDeleteGraceDays) * shared.HoursPerDay * time.Hour,
		PATDefaultTTL:             time.Duration(cfg.DefaultPATExpiryDays) * shared.HoursPerDay * time.Hour,
		PATMaxTTL:                 time.Duration(cfg.MaxPATExpiryDays) * shared.HoursPerDay * time.Hour,
		PATRotationGrace:          time.Duration(cfg.patRotationGraceMinutes()) * time.Minute,
		PATRotationGraceSet:       cfg.PATRotationGraceMinutes != nil,
		PATMaxRotationGrace:       time.Duration(cfg.PATMaxRotationGraceHours) * time.Hour,
		TOTPIssuer:                cfg.TOTPIssuer,
		TOTPEncryptionKey:         cfg.TOTPEncryptionKey,
		PreviousTOTPKeys:          sortedPreviousTOTPKeys(cfg.PreviousTOTPKeys),
		TOTPKeyring:               buildTOTPKeyring(cfg),
		StepUpWindow:              time.Duration(cfg.StepUpWindowMinutes) * time.Minute,
		DefaultPersonalTeamName:   cfg.DefaultPersonalTeamName,
		DefaultPasskeyNickname:    cfg.DefaultPasskeyNickname,
		InvitationTTL:             time.Duration(cfg.InvitationTTLHours) * time.Hour,
		EmailChangeTTL:            time.Duration(cfg.EmailChangeTTLMinutes) * time.Minute,
		FactorChallengeTTL:        time.Duration(cfg.FactorChallengeTTLMinutes) * time.Minute,
		FirstFactorWindow:         time.Duration(cfg.FirstFactorWindowMinutes) * time.Minute,
		FactorAlertTTL:            time.Duration(cfg.FactorAlertTTLHours) * time.Hour,
		LoginPath:                 cfg.Routes.LoginPath,
		TeamInvitePathPrefix:      cfg.Routes.TeamInvitePathPrefix,
		EmailChangeCancelPath:     cfg.Routes.EmailChangeCancelPath,
		MaxTeamsPerUser:           cfg.MaxTeamsPerUser,
	}
	rates := shared.RateLimitSettings{
		PublicPerIP:    cfg.PublicRateLimitPerIP,
		PublicPerEmail: cfg.PublicRateLimitPerEmail,
		AuthAction:     cfg.AuthActionRateLimit,
		Invite:         cfg.InviteRateLimit,
	}
	return cust, rates
}

func buildTOTPKeyring(cfg Config) *kcrypto.Keyring {
	secret := cfg.TOTPEncryptionKey.ExposeSecret()
	if strings.TrimSpace(secret) == "" {
		return nil
	}
	if len(strings.TrimSpace(secret)) < minTOTPEncryptionKeyLen {
		panic("iam: totp_encryption_key must be at least 32 characters")
	}
	kid := strings.TrimSpace(cfg.TOTPKeyID)
	if kid == "" {
		kid = defaultTOTPKeyID
	}
	var prev map[string]string
	if len(cfg.PreviousTOTPKeys) > 0 {
		prev = make(map[string]string, len(cfg.PreviousTOTPKeys))
		for _, prevKID := range slices.Sorted(maps.Keys(cfg.PreviousTOTPKeys)) {
			prevSecret := cfg.PreviousTOTPKeys[prevKID]
			prev[strings.TrimSpace(prevKID)] = prevSecret.ExposeSecret()
		}
	}
	kr, err := kcrypto.NewKeyringFromSecret(kid, secret, prev)
	if err != nil {
		panic(fmt.Sprintf("iam: build TOTP keyring: %v", err))
	}
	return kr
}

func sortedPreviousTOTPKeys(prev map[string]config.Secret) []config.Secret {
	if len(prev) == 0 {
		return nil
	}
	out := make([]config.Secret, 0, len(prev))
	for _, kid := range slices.Sorted(maps.Keys(prev)) {
		if sec := prev[kid]; !sec.IsEmpty() {
			out = append(out, sec)
		}
	}
	return out
}

// CredentialResolver returns the public listener's inbound credential authenticator.
func (m *Module) CredentialResolver() public.CredentialResolver {
	return m.credSvc
}

// HostAdminAdapter returns the same-transaction SPI adapter allowing an authorized host governance plane
// to execute customer/team lifecycle mutations inside OSS IAM without cross-schema DML.
func (m *Module) HostAdminAdapter() iamspi.HostAdminAdapter {
	return m.directorySvc
}

// RegisteredOAuthProviders returns the sorted lowercase names of all customer-plane
// external identity providers registered in IAM's IdentityProviderRegistry.
func (m *Module) RegisteredOAuthProviders() []string {
	if m == nil || m.providers == nil {
		return nil
	}
	return m.providers.Names(iamspi.IdentityPlaneCustomer)
}

// CustomerOAuthProviderDisplayNames returns optional custom display labels declared by
// registered customer-plane external identity providers, keyed by normalized provider name.
func (m *Module) CustomerOAuthProviderDisplayNames() map[string]string {
	if m == nil || m.providers == nil {
		return nil
	}
	return m.providers.DisplayNames(iamspi.IdentityPlaneCustomer)
}

// CustomerAuthMethods returns the deterministic list of customer sign-in methods
// advertised by this IAM module (optional email_otp when an outbound mailer, job enqueuer, and otp_pepper are wired,
// optional password, optional passkey, and oauth_<provider> for every registered customer-plane IdentityProvider).
func (m *Module) CustomerAuthMethods() []string {
	if m == nil {
		return nil
	}
	methods := make([]string, 0, 3+len(m.RegisteredOAuthProviders()))
	if m.emailOTPEnabled {
		methods = append(methods, metrics.AuthnMethodEmailOTP)
	}
	if m.localPasswordEnabled {
		methods = append(methods, metrics.AuthnMethodPassword)
	}
	if m.webAuthnEnabled {
		methods = append(methods, metrics.AuthnMethodPasskey)
	}
	for _, name := range m.RegisteredOAuthProviders() {
		methods = append(methods, metrics.AuthnMethodOAuthPrefix+name)
	}
	return methods
}

// ValidatePrimaryAuth enforces the fail-fast invariant that at least one primary
// registration/login method (email_otp, local_password, or a customer OAuth/OIDC provider)
// is active. Passkey-only deployments cannot register user #1 and therefore fail fast.
func (m *Module) ValidatePrimaryAuth() error {
	if m == nil {
		return errors.New("iam: module is nil")
	}
	if m.emailOTPEnabled || m.localPasswordEnabled || len(m.RegisteredOAuthProviders()) > 0 {
		return nil
	}
	return errors.New("iam: at least one primary customer authentication method must be enabled (configure an outbound mailer for email_otp, enable iam.local_password, or configure a customer OAuth/OIDC provider)")
}

// NeedsInitialSetup reports whether a single_tenant deployment has not yet bootstrapped its initial owner and default team.
func (m *Module) NeedsInitialSetup(ctx context.Context) (bool, error) {
	if m == nil || m.identitySvc == nil {
		return false, nil
	}
	return m.identitySvc.NeedsInitialSetup(ctx)
}

// DefaultTeamID returns the unique default team UUID in single_tenant mode once initialized.
func (m *Module) DefaultTeamID(ctx context.Context) (uuid.UUID, bool, error) {
	if m == nil || m.identitySvc == nil {
		return uuid.Nil(), false, nil
	}
	return m.identitySvc.DefaultTeamID(ctx)
}

// ResetPasswordByEmail replaces a customer's local password and revokes all active browser sessions.
// Intended for operator CLI recovery workflows such as `memoh-oss reset-password`.
func (m *Module) ResetPasswordByEmail(ctx context.Context, email, newPassword string) error {
	if m == nil || m.identitySvc == nil {
		return shared.NotConfigured("identity service")
	}
	return m.identitySvc.ResetPasswordByEmail(ctx, email, newPassword)
}

// ResetUserMFAByEmail removes every TOTP factor, passkey, and recovery code of the customer identified by email,
// revokes all active browser sessions, and emits an audited security alert.
// Intended for operator CLI recovery workflows such as `memoh-oss reset-mfa`.
func (m *Module) ResetUserMFAByEmail(ctx context.Context, email string) (public.MFAResetResult, error) {
	if m == nil || m.directorySvc == nil {
		return public.MFAResetResult{}, shared.NotConfigured("directory service")
	}
	return m.directorySvc.ResetUserMFAByEmail(ctx, email, m.clock.Now())
}

// ForceTransferTeamOwnership transfers ownership of the team identified by teamRef (ID, slug, or empty
// for the default team in single-tenant mode) to the active team member identified by newOwnerEmail.
// Intended for operator CLI recovery workflows such as `memoh-oss transfer-team-owner`.
func (m *Module) ForceTransferTeamOwnership(ctx context.Context, teamRef, newOwnerEmail string) (public.TeamOwnershipTransferResult, error) {
	if m == nil || m.directorySvc == nil {
		return public.TeamOwnershipTransferResult{}, shared.NotConfigured("directory service")
	}
	return m.directorySvc.ForceTransferTeamOwnershipByRef(ctx, teamRef, newOwnerEmail, m.clock.Now())
}

// SiteFeatures implements app.FeatureProvider and reports the active customer-discoverable IAM capability identifiers.
func (m *Module) SiteFeatures() []string {
	if m == nil {
		return nil
	}
	features := make([]string, 0, 5)
	if m.emailOTPEnabled {
		features = append(features, "iam.email_change", "iam.invite_email")
	} else {
		features = append(features, "iam.invite_link")
	}
	if m.tenancyMode == public.TenancyModeMulti {
		features = append(features, "iam.multi_team")
	}
	if m.webAuthnEnabled {
		features = append(features, "iam.passkey")
	}
	if m.totpEnabled {
		features = append(features, "iam.totp")
	}
	slices.Sort(features)
	return features
}

// TenancyMode returns the effective IAM tenancy topology (single_tenant or multi_tenant).
func (m *Module) TenancyMode() public.TenancyMode {
	if m == nil {
		return ""
	}
	return m.tenancyMode
}

// AdmissionPolicy returns the configured static IAM customer signup admission switches.
func (m *Module) AdmissionPolicy() public.AdmissionPolicy {
	if m == nil {
		return public.AdmissionPolicy{}
	}
	return m.admissionPolicy
}

// RequireSignupConfirmation reports whether new OAuth and email OTP signups require explicit pre-signup confirmation.
func (m *Module) RequireSignupConfirmation() bool {
	if m == nil {
		return false
	}
	return m.requireSignupConfirmation
}

// RequiredLegalDocuments returns a defensive copy of the server-required legal agreements advertised during signup.
func (m *Module) RequiredLegalDocuments() []public.LegalDocument {
	if m == nil {
		return nil
	}
	return slices.Clone(m.requiredLegalDocuments)
}

// ResolveAdmissionPolicy returns the effective runtime IAM customer signup admission policy,
// delegating to any wired SignupAdmissionHook or falling back to configured static switches.
func (m *Module) ResolveAdmissionPolicy(ctx context.Context) public.AdmissionPolicy {
	if m == nil {
		return public.AdmissionPolicy{}
	}
	if m.signupAdmission != nil {
		return m.signupAdmission.EffectivePolicy(ctx, m.admissionPolicy)
	}
	return m.admissionPolicy
}

// GetTeamSummary retrieves both the Team record and its primary OWNER inside a single team-scoped FORCE RLS read transaction.
func (m *Module) GetTeamSummary(ctx context.Context, teamID public.TeamID) (public.TeamSummary, error) {
	return m.teamSvc.GetTeamSummary(ctx, teamID)
}

// TeamActiveChecker returns a read-only same-transaction SPI guard for peer domains to verify
// team active status after acquiring the shared team lifecycle advisory lock.
func (m *Module) TeamActiveChecker() iamspi.TeamActiveChecker {
	return m.teamSvc
}

// GetTeamByIDGlobal retrieves any Team by ID.
func (m *Module) GetTeamByIDGlobal(ctx context.Context, teamID public.TeamID) (public.Team, error) {
	return m.teamSvc.GetTeamByIDGlobal(ctx, teamID)
}

// ListTeamsByIDsGlobal batch-fetches teams by ID without N+1 queries.
func (m *Module) ListTeamsByIDsGlobal(ctx context.Context, teamIDs []public.TeamID) (map[public.TeamID]public.Team, error) {
	return m.teamSvc.ListTeamsByIDsGlobal(ctx, teamIDs)
}

// GetTeamPrimaryOwner returns the primary OWNER UserID for teamID.
func (m *Module) GetTeamPrimaryOwner(ctx context.Context, teamID public.TeamID) (public.UserID, error) {
	return m.teamSvc.GetTeamPrimaryOwner(ctx, teamID)
}

// IsTeamMember reports whether userID is an active member of an ACTIVE teamID.
func (m *Module) IsTeamMember(ctx context.Context, teamID public.TeamID, userID public.UserID) (bool, error) {
	return m.teamSvc.IsTeamMember(ctx, teamID, userID)
}

// ListOwnedActiveTeams returns all non-deleted teams owned by ownerUserID using actor-scoped RLS.
func (m *Module) ListOwnedActiveTeams(ctx context.Context, ownerUserID public.UserID) ([]public.Team, error) {
	return m.teamSvc.ListOwnedActiveTeams(ctx, ownerUserID)
}

// GetUserByIDGlobal fetches a customer profile by UserID using the cross-tenant read handle.
func (m *Module) GetUserByIDGlobal(ctx context.Context, userID public.UserID) (public.User, error) {
	return m.directorySvc.GetUserByIDGlobal(ctx, userID)
}

// ListUsersByIDsGlobal batch-fetches customer profiles by UserID using the cross-tenant read handle.
func (m *Module) ListUsersByIDsGlobal(ctx context.Context, userIDs []public.UserID) (map[public.UserID]public.User, error) {
	return m.directorySvc.ListUsersByIDsGlobal(ctx, userIDs)
}

// GetUserByEmailGlobal fetches a customer profile by normalized email address using the cross-tenant read handle.
func (m *Module) GetUserByEmailGlobal(ctx context.Context, email string) (public.User, error) {
	return m.directorySvc.GetUserByEmailGlobal(ctx, email)
}

// ListUsersByEmailsGlobal batch-fetches customer profiles keyed by normalized email address.
func (m *Module) ListUsersByEmailsGlobal(ctx context.Context, emails []string) (map[string]public.User, error) {
	return m.directorySvc.ListUsersByEmailsGlobal(ctx, emails)
}

// SearchTeamsAdmin searches non-deleted teams by slug or display name on the cross-tenant read handle.
func (m *Module) SearchTeamsAdmin(ctx context.Context, query string, limit int32) ([]public.Team, error) {
	return m.directorySvc.SearchTeamsAdmin(ctx, query, limit)
}

// ListTeamsBySlugsGlobal batch-fetches non-deleted teams matching slugs on the cross-tenant read handle.
func (m *Module) ListTeamsBySlugsGlobal(ctx context.Context, slugs []string) ([]public.Team, error) {
	return m.directorySvc.ListTeamsBySlugsGlobal(ctx, slugs)
}

// GetTeamLifecycleState returns the authoritative secret-free lifecycle snapshot for teamID.
func (m *Module) GetTeamLifecycleState(ctx context.Context, teamID public.TeamID) (public.TeamLifecycleState, error) {
	if m == nil || m.identitySvc == nil {
		return public.TeamLifecycleState{}, shared.NotConfigured("identity service")
	}
	return m.identitySvc.GetTeamLifecycleState(ctx, teamID)
}

// GetUserLifecycleState returns the authoritative secret-free lifecycle snapshot for userID.
func (m *Module) GetUserLifecycleState(ctx context.Context, userID public.UserID) (public.UserLifecycleState, error) {
	if m == nil || m.identitySvc == nil {
		return public.UserLifecycleState{}, shared.NotConfigured("identity service")
	}
	return m.identitySvc.GetUserLifecycleState(ctx, userID)
}

// RegisterPublic mounts customer-plane memoh.iam.v1 AuthService, AccountService, TeamService, and CredentialService procedures.
func (m *Module) RegisterPublic(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	m.handlers.RegisterPublic(reg, router)
}

// RegisterInternal mounts H2C memoh.iam.authz.v1.AuthzService procedures onto reg and router.
func (m *Module) RegisterInternal(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	m.handlers.RegisterInternal(reg, router)
}

// RegisterWorkers registers IAM's deferred team purge task and Type 2 periodic maintenance cleanup.
func (m *Module) RegisterWorkers(reg *jobs.Registry) {
	iamjobs.Register(reg, m.teamSvc, m.identitySvc, m.jobOpts)
}

// RegisterFlags registers IAM operational kill-switch definitions.
func (m *Module) RegisterFlags(reg *flags.Registry) error {
	if reg == nil {
		return nil
	}
	return reg.RegisterKillSwitches(public.KillSwitchDefinitions()...)
}
