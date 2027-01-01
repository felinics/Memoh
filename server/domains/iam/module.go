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

	"github.com/felinics/memoh/v2/server/domains/iam/internal/avatar"
	iamjobs "github.com/felinics/memoh/v2/server/domains/iam/internal/jobs"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/directory"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/factor"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/federation"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/identity"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/nativesession"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/tenant"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/webauthn"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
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
	"github.com/felinics/memoh/v2/server/kernel/storage"
)

var (
	_ app.PublicMounter              = (*Module)(nil)
	_ app.InternalMounter            = (*Module)(nil)
	_ app.WorkerRegistrar            = (*Module)(nil)
	_ app.FlagRegistrar              = (*Module)(nil)
	_ app.FeatureProvider            = (*Module)(nil)
	_ public.TenantReader            = (*Module)(nil)
	_ public.TenantMembershipReader  = (*Module)(nil)
	_ public.MemberCredentialChecker = (*Module)(nil)
	_ public.DirectoryReader         = (*Module)(nil)
	_ public.EmailDirectoryReader    = (*Module)(nil)
	_ public.LifecycleReader         = (*Module)(nil)
	_ factor.WebAuthnProvider        = (*webauthn.Provider)(nil)
	_ identity.AvatarStore           = (*avatar.Store)(nil)
	_ tenant.AvatarStore             = (*avatar.Store)(nil)
	_ transport.AvatarReader         = (*avatar.Store)(nil)
	_ iamjobs.AvatarDeleter          = (*avatar.Store)(nil)
	_ shared.NegativeCache           = (*store.LocalNegativeCache)(nil)
)

type resolvedInfra struct {
	tenantTx   db.TenantTransactor
	globalTx   db.GlobalTransactor
	actorRead  db.ActorReadRunner
	globalRead db.GlobalReader
	globalExec db.GlobalExec
	sysReader  db.SystemReadRunner
	limiter    redis.RateLimiter
	negCache   shared.NegativeCache
}

type serviceWiringDeps struct {
	cfg            Config
	deps           Dependencies
	infra          resolvedInfra
	store          *store.Store
	metrics        *metrics.Recorder
	policy         *shared.Policy
	custSettings   shared.CustomerSettings
	fedSettings    shared.FederationSettings
	rates          *shared.RateGuard
	mailer         *shared.OutboundMailer
	security       *shared.SecurityRecorder
	sessions       *shared.SessionHelper
	nativeRevoker  *shared.NativeRevocationCoordinator
	providers      *iamspi.IdentityProviderRegistry
	googleVerifier iamspi.IDTokenVerifier
	avatars        *avatar.Store
	clock          shared.Clock
}

type wiredServices struct {
	tenant        *tenant.Service
	factor        *factor.Service
	credential    *credential.Service
	identity      *identity.Service
	federation    *federation.Service
	nativeSession *nativesession.Service
	directory     *directory.Service
}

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
	// AvatarStorage optionally supplies IAM's dedicated object storage store for user and tenant avatars.
	// Omitting disables avatar upload and serving.
	AvatarStorage storage.Store
	// Limiter optionally overrides the Redis-backed rate limiter for public and auth-action buckets.
	Limiter redis.RateLimiter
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
	// Extension injects SPI tenant admission middlewares, member removal hooks, signup admission provider,
	// extra identity providers, permission contributors, and outbound transactional mailer.
	Extension iamspi.Extension
}

// Module wires IAM persistence, orthogonal domain services, metrics, workers, and ConnectRPC transport.
type Module struct {
	tenancyMode               public.TenancyMode
	admissionPolicy           public.AdmissionPolicy
	primaryAuthMethod         string
	oauthDisplayOrder         []string
	requireSignupConfirmation bool
	requiredLegalDocuments    []public.LegalDocument
	signupAdmission           iamspi.SignupAdmissionProvider
	emailOTPEnabled           bool
	localPasswordEnabled      bool
	webAuthnEnabled           bool
	webAuthnRPID              string
	googleOneTapEnabled       bool
	totpEnabled               bool
	avatarUploadEnabled       bool
	clock                     shared.Clock
	policy                    *shared.Policy
	providers                 *iamspi.IdentityProviderRegistry
	tenantSvc                 *tenant.Service
	credSvc                   *credential.Service
	identitySvc               *identity.Service
	federationSvc             *federation.Service
	nativeSessionSvc          *nativesession.Service
	directorySvc              *directory.Service
	handlers                  *transport.Handlers
	jobOpts                   iamjobs.Options
}

// New constructs IAM with explicit dependencies and an orthogonal, acyclic service graph.
func New(cfg Config, deps Dependencies) *Module {
	cfg = cfg.withOperationalDefaults().withFederationDefaults()
	infra := resolveInfra(deps)
	st := store.New()
	clock := shared.NewClock(deps.Now)
	rec := metrics.New(deps.MeterProvider, deps.Logger)
	policy := shared.NewPolicy(deps.Extension.PermissionContributors, strings.TrimSpace(cfg.CredentialEnvironment))
	custSettings, rateSettings := buildSettings(cfg)
	rates := shared.NewRateGuard(infra.limiter, rec, rateSettings)
	mailer := shared.NewOutboundMailer(deps.Extension.Mailer, deps.Jobs, deps.Logger)
	security := shared.NewSecurityRecorder(st, deps.Events, deps.LocaleMatcher, rec, clock)
	sessions := shared.NewSessionHelper(infra.globalTx, infra.actorRead, st, security, mailer, rates, clock, custSettings)
	nativeRevoker := shared.NewNativeRevocationCoordinator(st, deps.Extension.NativeSessionRevocationHooks, infra.negCache, deps.Logger)
	providers, googleVerifier, fedSettings, transportOpts := buildFederationWiring(
		cfg, deps.Extension.IdentityProviders, deps.MeterProvider, deps.TracerProvider, deps.Logger, deps.Now,
	)
	sessions.AttachIdentityProviders(providers)
	emailOTPEnabled := mailer.CanEnqueue() && !cfg.OTPPepper.IsEmpty()
	transportOpts.EmailChangeEnabled = emailOTPEnabled
	transportOpts.Now = clock.Now
	if path := strings.TrimSpace(deps.Extension.RestrictedSignupRedirectPath); path != "" {
		transportOpts.RestrictedSignupPath = path
	}
	var avatarStore *avatar.Store
	if deps.AvatarStorage != nil {
		avatarStore = avatar.NewStore(deps.AvatarStorage, deps.Logger)
	}
	transportOpts.AvatarsEnabled = avatarStore != nil
	transportOpts.AvatarPublicBaseURL = cfg.AvatarStorage.NormalizedPublicBaseURL()

	svcs := wireServices(serviceWiringDeps{
		cfg: cfg, deps: deps, infra: infra, store: st, metrics: rec, policy: policy,
		custSettings: custSettings, fedSettings: fedSettings, rates: rates, mailer: mailer,
		security: security, sessions: sessions, nativeRevoker: nativeRevoker, providers: providers, googleVerifier: googleVerifier, avatars: avatarStore, clock: clock,
	})
	handlers := buildTransportHandlers(svcs, providers, avatarStore, transportOpts)
	return assembleModule(cfg, deps, custSettings, clock, policy, providers, googleVerifier, avatarStore, emailOTPEnabled, svcs, handlers)
}

func assembleModule(
	cfg Config,
	deps Dependencies,
	custSettings shared.CustomerSettings,
	clock shared.Clock,
	policy *shared.Policy,
	providers *iamspi.IdentityProviderRegistry,
	googleVerifier iamspi.IDTokenVerifier,
	avatarStore *avatar.Store,
	emailOTPEnabled bool,
	svcs wiredServices,
	handlers *transport.Handlers,
) *Module {
	return &Module{
		tenancyMode:               cfg.Tenancy.Mode,
		admissionPolicy:           cfg.Admission.Policy(),
		primaryAuthMethod:         strings.TrimSpace(cfg.PrimaryAuthMethod),
		oauthDisplayOrder:         normalizedOAuthDisplayOrder(cfg.OAuth.DisplayOrder),
		requireSignupConfirmation: cfg.Signup.RequireSignupConfirmation,
		requiredLegalDocuments:    cfg.Signup.LegalDocuments(),
		signupAdmission:           deps.Extension.SignupAdmission,
		emailOTPEnabled:           emailOTPEnabled,
		localPasswordEnabled:      cfg.LocalPassword.Enabled,
		webAuthnEnabled:           cfg.WebAuthn.Enabled(),
		webAuthnRPID:              configuredWebAuthnRPID(cfg.WebAuthn),
		googleOneTapEnabled:       cfg.OAuth.Google.Enabled && cfg.OAuth.Google.OneTapEnabled && hasGoogleIDTokenVerifier(googleVerifier),
		totpEnabled:               custSettings.TOTPKeyring != nil,
		avatarUploadEnabled:       avatarStore != nil,
		clock:                     clock,
		policy:                    policy,
		providers:                 providers,
		tenantSvc:                 svcs.tenant,
		credSvc:                   svcs.credential,
		identitySvc:               svcs.identity,
		federationSvc:             svcs.federation,
		nativeSessionSvc:          svcs.nativeSession,
		directorySvc:              svcs.directory,
		handlers:                  handlers,
		jobOpts:                   newModuleJobOptions(cfg, deps, avatarStore),
	}
}

func buildTransportHandlers(svcs wiredServices, providers *iamspi.IdentityProviderRegistry, avatars *avatar.Store, opts transport.Options) *transport.Handlers {
	var avatarReader transport.AvatarReader
	if avatars != nil {
		avatarReader = avatars
	}
	return transport.New(transport.Services{
		AuthIdentity:      svcs.identity,
		AuthFactor:        svcs.factor,
		AuthFederation:    svcs.federation,
		AccountIdentity:   svcs.identity,
		AccountFactor:     svcs.factor,
		AccountFederation: svcs.federation,
		Tenant:            svcs.tenant,
		Credential:        svcs.credential,
		NativeSession:     svcs.nativeSession,
		Authz:             svcs.credential,
		Providers:         providers,
		Avatars:           avatarReader,
	}, opts)
}

func configuredWebAuthnRPID(cfg WebAuthnConfig) string {
	if !cfg.Enabled() {
		return ""
	}
	return strings.TrimSpace(cfg.RPID)
}

func hasGoogleIDTokenVerifier(verifier iamspi.IDTokenVerifier) bool {
	return verifier != nil && strings.TrimSpace(verifier.ClientID()) != ""
}

func newModuleJobOptions(cfg Config, deps Dependencies, avatars *avatar.Store) iamjobs.Options {
	var avatarDeleter iamjobs.AvatarDeleter
	if avatars != nil {
		avatarDeleter = avatars
	}
	return iamjobs.Options{
		Enqueuer:             deps.Jobs,
		Avatars:              avatarDeleter,
		PurgeSweeperInterval: cfg.PurgeSweeperInterval,
		CleanupInterval:      cfg.CleanupInterval,
		CleanupTimeout:       cfg.CleanupTimeout,
		CleanupBatchLimit:    cfg.CleanupBatchLimit,
		Now:                  deps.Now,
	}
}

func resolveInfra(deps Dependencies) resolvedInfra {
	out := resolvedInfra{
		sysReader: deps.SystemReader,
		limiter:   deps.Limiter,
		negCache:  store.NewLocalNegativeCache(),
	}
	if deps.Pool != nil {
		out.tenantTx = deps.Pool
		out.globalTx = deps.Pool
		out.actorRead = deps.Pool
		out.globalRead = deps.Pool
		out.globalExec = deps.Pool
	}
	if out.limiter == nil && deps.Redis.Enabled() {
		out.limiter = redis.NewRateLimiter(deps.Redis)
	}
	return out
}

func wireServices(w serviceWiringDeps) wiredServices {
	wa := initWebAuthn(w.cfg.WebAuthn, w.cfg.FactorChallengeTTLMinutes)
	ephemeral := redis.NewEphemeralStore(w.deps.Redis, redis.WithEphemeralClock(w.clock.Now))
	ceremonies := store.NewCeremonyStore(ephemeral, w.clock.Now)

	tenantAvatars, identityAvatars := resolveAvatarStorePorts(w.avatars)
	memberRevoker := shared.MemberAccessRevoker{Policy: w.policy, Hooks: w.deps.Extension.MemberAccessRevocationHooks}
	tenantSvc := tenant.New(tenant.Deps{
		MemberRemovalHooks: w.deps.Extension.MemberRemovalHooks,
		MemberRevoker:      memberRevoker,
		Tx:                 w.infra.tenantTx, SystemReader: w.infra.sysReader, GlobalReader: w.deps.GlobalReader,
		Store: w.store, Avatars: tenantAvatars,
		SignupAdmission: w.deps.Extension.SignupAdmission, Events: w.deps.Events, Jobs: w.deps.Jobs, Flags: w.deps.Flags, Mailer: w.mailer,
		Middlewares: w.deps.Extension.TenantAdmissionMiddlewares, Sessions: w.sessions, Security: w.security,
		Rates: w.rates, Policy: w.policy, Metrics: w.metrics, Locale: w.deps.LocaleMatcher, CursorSealer: w.deps.CursorSealer,
		Logger: w.deps.Logger, Clock: w.clock, Settings: w.custSettings,
	})
	factorSvc := factor.New(factor.Deps{
		Store: w.store, Ceremonies: ceremonies,
		WebAuthn: wa, Sessions: w.sessions, Security: w.security,
		Mailer: w.mailer, Rates: w.rates, Metrics: w.metrics, Locale: w.deps.LocaleMatcher, Logger: w.deps.Logger, Clock: w.clock, Settings: w.custSettings,
	})
	nativeSvc := wireNativeSessionService(w)
	credSvc := credential.New(credential.Deps{
		RevokeUnconfirmed: nativeSvc.RevokeUnconfirmedEnrollmentSession,
		Tx:                w.infra.tenantTx, GlobalTx: w.infra.globalTx, GlobalRead: w.infra.globalRead, GlobalExec: w.infra.globalExec,
		Store: w.store, NegCache: w.infra.negCache,
		Sessions: w.sessions, Security: w.security, Policy: w.policy, Metrics: w.metrics, CursorSealer: w.deps.CursorSealer,
		Logger: w.deps.Logger, Clock: w.clock, Settings: w.custSettings,
	})
	identitySvc := identity.New(identity.Deps{
		Tx: w.infra.tenantTx, GlobalRead: w.infra.globalRead, GlobalExec: w.infra.globalExec,
		Store: w.store, Ceremonies: ceremonies, Avatars: identityAvatars,
		Events: w.deps.Events, Jobs: w.deps.Jobs,
		SignupAdmission: w.deps.Extension.SignupAdmission,
		Middlewares:     w.deps.Extension.TenantAdmissionMiddlewares,
		TenantSvc:       tenantSvc, FactorSvc: factorSvc, Sessions: w.sessions, NativeRevoker: w.nativeRevoker, Security: w.security,
		Mailer: w.mailer, Rates: w.rates, Policy: w.policy, Metrics: w.metrics, Locale: w.deps.LocaleMatcher, CursorSealer: w.deps.CursorSealer,
		Logger: w.deps.Logger, Clock: w.clock, Settings: w.custSettings,
	})
	return wiredServices{
		tenant:        tenantSvc,
		factor:        factorSvc,
		credential:    credSvc,
		identity:      identitySvc,
		federation:    wireFederationService(w, ceremonies, factorSvc, credSvc, identitySvc),
		nativeSession: nativeSvc,
		directory:     wireDirectoryService(w, memberRevoker),
	}
}

func resolveAvatarStorePorts(avatars *avatar.Store) (tenant.AvatarStore, identity.AvatarStore) {
	if avatars == nil {
		return nil, nil
	}
	return avatars, avatars
}

func wireFederationService(
	w serviceWiringDeps,
	ceremonies *store.CeremonyStore,
	factorSvc *factor.Service,
	credSvc *credential.Service,
	identitySvc *identity.Service,
) *federation.Service {
	return federation.New(federation.Deps{
		Store: w.store, Ceremonies: ceremonies,
		Providers: w.providers, GoogleIDTokenVerifier: w.googleVerifier, FactorSvc: factorSvc, CredSvc: credSvc, IdentitySvc: identitySvc,
		Sessions: w.sessions, Security: w.security, Mailer: w.mailer, Rates: w.rates, Policy: w.policy, Metrics: w.metrics,
		Locale: w.deps.LocaleMatcher, Logger: w.deps.Logger, Clock: w.clock, CustomerSettings: w.custSettings, Settings: w.fedSettings,
	})
}

func wireNativeSessionService(w serviceWiringDeps) *nativesession.Service {
	return nativesession.New(nativesession.Deps{
		SystemReader:     w.infra.sysReader,
		PortalEnrollment: w.deps.Extension.PortalEnrollment,
		Store:            w.store,
		Sessions:         w.sessions,
		NativeRevoker:    w.nativeRevoker,
		LinkCredChecker:  w.deps.Extension.NativeLinkCredentialChecker,
		Security:         w.security,
		Rates:            w.rates,
		Policy:           w.policy,
		Logger:           w.deps.Logger,
		Clock:            w.clock,
		CustomerSettings: w.custSettings,
		FedSettings:      w.fedSettings,
	})
}

func wireDirectoryService(w serviceWiringDeps, memberRevoker shared.MemberAccessRevoker) *directory.Service {
	return directory.New(directory.Deps{
		SystemReader: w.infra.sysReader, GlobalReader: w.deps.GlobalReader, GlobalTx: w.infra.globalTx,
		Store: w.store, NativeRevoker: w.nativeRevoker, MemberRevoker: memberRevoker,
		Events: w.deps.Events, Mailer: w.mailer, Locale: w.deps.LocaleMatcher, TenancyMode: w.cfg.Tenancy.Mode,
		SecurityAlertTTL: w.custSettings.SecurityAlertTTLOrDefault(),
		NegCache:         w.infra.negCache, Security: w.security,
	})
}

func initWebAuthn(cfg WebAuthnConfig, challengeTTLMinutes int) factor.WebAuthnProvider {
	// Surface non-empty invalid relying-party configuration immediately at startup; empty config leaves passkeys disabled.
	if !cfg.enabled() {
		return nil
	}
	wa, err := webauthn.New(webauthn.Config{
		RPID:             cfg.RPID,
		RPDisplayName:    cfg.RPDisplayName,
		RPOrigins:        cfg.effectiveRPOrigins(),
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
		FrontendBaseURL:           cfg.FrontendBaseURL,
		TenancyMode:               cfg.Tenancy.Mode,
		SingleTenantName:          cfg.Tenancy.SingleTenant.DefaultTenantName,
		SingleTenantSlug:          cfg.Tenancy.SingleTenant.DefaultTenantSlug,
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
		SessionIdleTTL:            time.Duration(cfg.SessionIdleTTLHours) * time.Hour,
		SessionMaxTTL:             time.Duration(cfg.SessionMaxTTLHours) * time.Hour,
		TenantDeletionGrace:       time.Duration(cfg.TenantDeleteGraceDays) * shared.HoursPerDay * time.Hour,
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
		DefaultPersonalTenantName: cfg.DefaultPersonalTenantName,
		DefaultPasskeyNickname:    cfg.DefaultPasskeyNickname,
		InvitationTTL:             time.Duration(cfg.InvitationTTLHours) * time.Hour,
		EmailChangeTTL:            time.Duration(cfg.EmailChangeTTLMinutes) * time.Minute,
		FactorChallengeTTL:        time.Duration(cfg.FactorChallengeTTLMinutes) * time.Minute,
		FirstFactorWindow:         time.Duration(cfg.FirstFactorWindowMinutes) * time.Minute,
		SecurityAlertTTL:          time.Duration(cfg.SecurityAlertTTLHours) * time.Hour,
		LoginPath:                 cfg.Routes.LoginPath,
		LoginMagicPath:            cfg.Routes.LoginMagicPath,
		TenantInvitePathPrefix:    cfg.Routes.TenantInvitePathPrefix,
		EmailChangeCancelPath:     cfg.Routes.EmailChangeCancelPath,
		MaxTenantsPerUser:         cfg.MaxTenantsPerUser,
	}
	rates := shared.RateLimitSettings{
		PublicPerIP:    cfg.PublicRateLimitPerIP,
		PublicPerEmail: cfg.PublicRateLimitPerEmail,
		AuthAction:     cfg.AuthActionRateLimit,
		Invite:         cfg.InviteRateLimit,
		Window:         cfg.RateLimitWindow,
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

// CheckMemberCredential rechecks a trusted principal and permission by public record ID, not by bearer token.
func (m *Module) CheckMemberCredential(ctx context.Context, tenant, member, principal uuid.UUID, kind authctx.CredentialKind, credentialID string, required authctx.Permission) error {
	return m.credSvc.CheckMemberCredential(ctx, tenant, member, principal, kind, credentialID, required)
}

// HostAdminAdapter returns the same-transaction SPI adapter allowing an authorized host governance plane
// to execute customer/tenant lifecycle mutations inside OSS IAM without cross-schema DML.
func (m *Module) HostAdminAdapter() iamspi.HostAdminAdapter {
	return m.directorySvc
}

// RegisteredOAuthProviders returns the sorted lowercase names of all external
// identity providers registered in IAM's IdentityProviderRegistry.
func (m *Module) RegisteredOAuthProviders() []string {
	if m == nil || m.providers == nil {
		return nil
	}
	return m.providers.Names()
}

// CustomerOAuthProviderDisplayNames returns optional custom display labels declared by
// registered external identity providers, keyed by normalized provider name.
func (m *Module) CustomerOAuthProviderDisplayNames() map[string]string {
	if m == nil || m.providers == nil {
		return nil
	}
	return m.providers.DisplayNames()
}

// CustomerAuthMethods returns the deterministic list of customer sign-in methods
// advertised by this IAM module (optional email_otp when an outbound mailer, job enqueuer, and otp_pepper are wired,
// optional password, optional passkey, and oauth_<provider> for every registered customer-plane IdentityProvider,
// ordered by iam.oauth.display_order first and remaining registered providers alphabetically).
func (m *Module) CustomerAuthMethods() []string {
	if m == nil {
		return nil
	}
	orderedProviders := OrderOAuthProviders(m.RegisteredOAuthProviders(), m.oauthDisplayOrder)
	methods := make([]string, 0, 3+len(orderedProviders))
	if m.emailOTPEnabled {
		methods = append(methods, metrics.AuthnMethodEmailOTP)
	}
	if m.localPasswordEnabled {
		methods = append(methods, metrics.AuthnMethodPassword)
	}
	if m.webAuthnEnabled {
		methods = append(methods, metrics.AuthnMethodPasskey)
	}
	for _, name := range orderedProviders {
		methods = append(methods, metrics.AuthnMethodOAuthPrefix+name)
	}
	return methods
}

// PrimaryAuthMethod returns the configured preferred customer authentication method, or empty string when unset.
func (m *Module) PrimaryAuthMethod() string {
	if m == nil {
		return ""
	}
	return m.primaryAuthMethod
}

// WebAuthnRPID returns the configured WebAuthn relying party identifier when passkeys are enabled, or empty string otherwise.
func (m *Module) WebAuthnRPID() string {
	if m == nil || !m.webAuthnEnabled {
		return ""
	}
	return m.webAuthnRPID
}

// ValidatePrimaryAuth enforces the fail-fast invariant that at least one primary
// registration/login method (email_otp, local_password, or a customer OAuth/OIDC provider)
// is active, and that any configured primary_auth_method matches an enabled customer auth method.
// Passkey-only deployments cannot register user #1 and therefore fail fast.
func (m *Module) ValidatePrimaryAuth() error {
	if m == nil {
		return errors.New("iam: module is nil")
	}
	if !m.emailOTPEnabled && !m.localPasswordEnabled && len(m.RegisteredOAuthProviders()) == 0 {
		return errors.New("iam: at least one primary customer authentication method must be enabled (configure an outbound mailer for email_otp, enable iam.local_password, or configure a customer OAuth/OIDC provider)")
	}
	if m.primaryAuthMethod != "" && !slices.Contains(m.CustomerAuthMethods(), m.primaryAuthMethod) {
		return fmt.Errorf("iam: primary_auth_method %q is not among enabled customer auth methods %v", m.primaryAuthMethod, m.CustomerAuthMethods())
	}
	return nil
}

// NeedsInitialSetup reports whether a single_tenant deployment has not yet bootstrapped its initial owner and default tenant.
func (m *Module) NeedsInitialSetup(ctx context.Context) (bool, error) {
	if m == nil || m.identitySvc == nil {
		return false, nil
	}
	return m.identitySvc.NeedsInitialSetup(ctx)
}

// DefaultTenantID returns the unique default tenant UUID in single_tenant mode once initialized.
func (m *Module) DefaultTenantID(ctx context.Context) (uuid.UUID, bool, error) {
	if m == nil || m.identitySvc == nil {
		return uuid.Nil(), false, nil
	}
	return m.identitySvc.DefaultTenantID(ctx)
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

// ForceTransferTenantOwnership transfers ownership of the tenant identified by tenantRef (ID, slug, or empty
// for the default tenant in single-tenant mode) to the active tenant member identified by newOwnerEmail.
// Intended for operator CLI recovery workflows such as `memoh-oss transfer-tenant-owner`.
func (m *Module) ForceTransferTenantOwnership(ctx context.Context, tenantRef, newOwnerEmail string) (public.TenantOwnershipTransferResult, error) {
	if m == nil || m.directorySvc == nil {
		return public.TenantOwnershipTransferResult{}, shared.NotConfigured("directory service")
	}
	return m.directorySvc.ForceTransferTenantOwnershipByRef(ctx, tenantRef, newOwnerEmail, m.clock.Now())
}

// SiteFeatures implements app.FeatureProvider and reports the active customer-discoverable IAM capability identifiers.
func (m *Module) SiteFeatures() []string {
	if m == nil {
		return nil
	}
	features := make([]string, 0, 7)
	if m.avatarUploadEnabled {
		features = append(features, "iam.avatar_upload")
	}
	if m.emailOTPEnabled {
		features = append(features, "iam.email_change", "iam.invite_email")
	} else {
		features = append(features, "iam.invite_link")
	}
	if m.tenancyMode == public.TenancyModeMulti {
		features = append(features, "iam.multi_tenant")
	}
	if m.webAuthnEnabled {
		features = append(features, "iam.passkey")
	}
	if m.googleOneTapEnabled {
		features = append(features, "iam.google_one_tap")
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
// delegating to any wired SignupAdmissionProvider or falling back to configured static switches.
func (m *Module) ResolveAdmissionPolicy(ctx context.Context) public.AdmissionPolicy {
	if m == nil {
		return public.AdmissionPolicy{}
	}
	if m.signupAdmission != nil {
		return m.signupAdmission.EffectivePolicy(ctx, m.admissionPolicy)
	}
	return m.admissionPolicy
}

// GetTenantSummary retrieves both the Tenant record and its primary OWNER inside a single tenant-scoped FORCE RLS read transaction.
func (m *Module) GetTenantSummary(ctx context.Context, tenantID public.TenantID) (public.TenantSummary, error) {
	return m.tenantSvc.GetTenantSummary(ctx, tenantID)
}

// MembershipGuard checks live tenant members in a caller-owned write transaction.
func (m *Module) MembershipGuard() iamspi.MembershipGuard { return m.tenantSvc }

// TenantLifecycleTxReader returns a read-only same-transaction SPI reader for peer domains to inspect
// live tenant lifecycle state after acquiring the shared tenant lifecycle advisory lock.
func (m *Module) TenantLifecycleTxReader() iamspi.TenantLifecycleTxReader {
	return m.tenantSvc
}

// NativeSessionLinkCoordinator returns the same-transaction SPI reader and coordinator for peer domains
// to verify parent native sessions and bind or clear link_tenant_id in canonical lock order.
func (m *Module) NativeSessionLinkCoordinator() iamspi.NativeSessionLinkCoordinator {
	return m.nativeSessionSvc
}

// EnrollmentSessionVerifier verifies browser and reuse candidates in the caller's read scope.
func (m *Module) EnrollmentSessionVerifier() iamspi.EnrollmentSessionVerifier {
	return m.nativeSessionSvc
}

// ReapExpiredPendingConfirmations revokes a bounded batch of unconfirmed new sessions.
func (m *Module) ReapExpiredPendingConfirmations(ctx context.Context, limit int) error {
	return m.nativeSessionSvc.ReapExpiredPendingConfirmations(ctx, limit)
}

// NativeLinkTicketResolver returns the short-lived LINK-audience ticket verifier for Workspace Link v8 handshakes.
func (m *Module) NativeLinkTicketResolver() public.NativeLinkTicketResolver {
	return m.credSvc
}

// GetTenantByIDGlobal retrieves any Tenant by ID.
func (m *Module) GetTenantByIDGlobal(ctx context.Context, tenantID public.TenantID) (public.Tenant, error) {
	return m.tenantSvc.GetTenantByIDGlobal(ctx, tenantID)
}

// ListTenantsByIDsGlobal batch-fetches tenants by ID without N+1 queries.
func (m *Module) ListTenantsByIDsGlobal(ctx context.Context, tenantIDs []public.TenantID) (map[public.TenantID]public.Tenant, error) {
	return m.tenantSvc.ListTenantsByIDsGlobal(ctx, tenantIDs)
}

// GetTenantPrimaryOwner returns the primary OWNER UserID for tenantID.
func (m *Module) GetTenantPrimaryOwner(ctx context.Context, tenantID public.TenantID) (public.UserID, error) {
	return m.tenantSvc.GetTenantPrimaryOwner(ctx, tenantID)
}

// IsTenantMember reports whether userID is an active member of an ACTIVE tenantID.
func (m *Module) IsTenantMember(ctx context.Context, tenantID public.TenantID, userID public.UserID) (bool, error) {
	return m.tenantSvc.IsTenantMember(ctx, tenantID, userID)
}

// FilterActiveTenantMembers returns which of userIDs are active users that currently belong to an ACTIVE tenantID (including suspended lifeline tenants).
func (m *Module) FilterActiveTenantMembers(ctx context.Context, tenantID public.TenantID, userIDs []public.UserID) (map[public.UserID]struct{}, error) {
	return m.tenantSvc.FilterActiveTenantMembers(ctx, tenantID, userIDs)
}

// ListOwnedActiveTenants returns all non-deleted tenants owned by ownerUserID using actor-scoped RLS.
func (m *Module) ListOwnedActiveTenants(ctx context.Context, ownerUserID public.UserID) ([]public.Tenant, error) {
	return m.tenantSvc.ListOwnedActiveTenants(ctx, ownerUserID)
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

// ListTenantsBySlugsGlobal batch-fetches non-deleted tenants matching slugs on the cross-tenant read handle.
func (m *Module) ListTenantsBySlugsGlobal(ctx context.Context, slugs []string) ([]public.Tenant, error) {
	return m.directorySvc.ListTenantsBySlugsGlobal(ctx, slugs)
}

// GetTenantLifecycleState returns the authoritative secret-free lifecycle snapshot for tenantID.
func (m *Module) GetTenantLifecycleState(ctx context.Context, tenantID public.TenantID) (public.TenantLifecycleState, error) {
	if m == nil || m.identitySvc == nil {
		return public.TenantLifecycleState{}, shared.NotConfigured("identity service")
	}
	return m.identitySvc.GetTenantLifecycleState(ctx, tenantID)
}

// GetUserLifecycleState returns the authoritative secret-free lifecycle snapshot for userID.
func (m *Module) GetUserLifecycleState(ctx context.Context, userID public.UserID) (public.UserLifecycleState, error) {
	if m == nil || m.identitySvc == nil {
		return public.UserLifecycleState{}, shared.NotConfigured("identity service")
	}
	return m.identitySvc.GetUserLifecycleState(ctx, userID)
}

// RegisterPublic mounts customer-plane memoh.iam.v1 AuthService, AccountService, TenantService, CredentialService, and NativeSessionService procedures.
func (m *Module) RegisterPublic(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	m.handlers.RegisterPublic(reg, router)
}

// RegisterNativeSessionService mounts memoh.iam.v1.NativeSessionService onto reg and router.
func (m *Module) RegisterNativeSessionService(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	m.handlers.RegisterNativeSessionService(reg, router)
}

// RegisterInternal mounts H2C memoh.iam.authz.v1.AuthzService procedures onto reg and router.
func (m *Module) RegisterInternal(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	m.handlers.RegisterInternal(reg, router)
}

// RegisterWorkers registers IAM's deferred tenant purge task and Type 2 periodic maintenance cleanup.
func (m *Module) RegisterWorkers(reg *jobs.Registry) {
	iamjobs.Register(reg, m.tenantSvc, m.identitySvc, m.jobOpts)
}

// RegisterFlags registers IAM operational kill-switch definitions.
func (m *Module) RegisterFlags(reg *flags.Registry) error {
	if reg == nil {
		return nil
	}
	return reg.RegisterKillSwitches(public.KillSwitchDefinitions()...)
}
