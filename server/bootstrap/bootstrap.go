package bootstrap

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/clientconnector"
	"github.com/felinics/memoh/v2/server/domains/agentsession"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	sessionspi "github.com/felinics/memoh/v2/server/domains/agentsession/spi"
	"github.com/felinics/memoh/v2/server/domains/iam"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/domains/notifications"
	notifspi "github.com/felinics/memoh/v2/server/domains/notifications/spi"
	"github.com/felinics/memoh/v2/server/domains/site"
	sitepub "github.com/felinics/memoh/v2/server/domains/site/public"
	"github.com/felinics/memoh/v2/server/domains/workspace"
	workspacespi "github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/buildinfo"
	"github.com/felinics/memoh/v2/server/kernel/circuitbreaker"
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

// Standard domain event River queue aliases.
const (
	// EventRelayQueue aliases the fast-polling River queue consuming 1-to-1 transactional outbox relay jobs.
	EventRelayQueue = app.QueueEventRelay
	// DomainEventsQueue aliases the canonical River queue consuming isolated domain event delivery jobs.
	DomainEventsQueue = app.QueueDomainEvents
)

// IAMPort exposes cross-domain IAM lookup and SPI contracts safe for overlay modules constructed before IAM finishes wiring.
type IAMPort interface {
	iampub.TenantReader
	iampub.TenantMembershipReader
	iampub.MemberCredentialChecker
	iampub.DirectoryReader
	iampub.EmailDirectoryReader
	// TenantLifecycleTxReader returns a same-transaction read-only SPI reader inspecting live tenant lifecycle state post lifecycle lock.
	TenantLifecycleTxReader() iamspi.TenantLifecycleTxReader
	// HostAdminAdapter returns the same-transaction host moderation SPI for public.iam_* lifecycle mutations.
	HostAdminAdapter() iamspi.HostAdminAdapter
}

// InfraDeps carries optional live runtime handles injected explicitly by cmd/ entrypoints.
// Passing a zero-value InfraDeps constructs routers, ConnectRPC registrars, and worker registries safely offline.
type InfraDeps struct {
	Pool               *db.Pool
	WorkerPool         *db.Pool
	SystemReader       db.SystemReadRunner
	GlobalReader       db.GlobalReader
	Redis              *redis.Client
	Limiter            redis.RateLimiter
	IAMAvatarStorage   storage.Store
	AgentMediaStorage  storage.Store
	Enqueuer           jobs.Enqueuer
	Flags              flags.Evaluator
	FlagStore          *flags.Store
	FlagRegistry       *flags.Registry
	BreakerRegistry    *circuitbreaker.Registry
	CursorSealer       *pagination.Sealer
	Logger             *slog.Logger
	ReadyChecks        []httpkit.ReadinessCheck
	Env                string
	Security           *SecurityConfig
	Worker             *jobs.WorkerConfig
	Events             *events.Config
	I18N               *i18n.Config
	IAM                *iam.Config
	Notifications      *notifications.Config
	Workspace          *workspace.Config
	AgentWakeup        *agentsession.WakeupConfig
	DisableAgentWakeup bool
	MeterProvider      metric.MeterProvider
	TracerProvider     trace.TracerProvider
	Now                func() time.Time

	// The combined host shares the agent worker's preflighted pool and wait policy.
	AgentEventsPool       *db.Pool
	AcceptNewDynamicWaits *bool
}

// CoreRuntime exposes constructed OSS core modules and infrastructure ports to overlay extensions.
type CoreRuntime struct {
	Pool             *db.Pool
	SystemReader     db.SystemReadRunner
	GlobalReader     db.GlobalReader
	WorkerPool       *db.Pool
	Events           events.Publisher
	Jobs             jobs.Enqueuer
	Flags            flags.Evaluator
	FlagRegistry     *flags.Registry
	FlagStore        *flags.Store
	BreakerRegistry  *circuitbreaker.Registry
	Redis            *redis.Client
	Limiter          redis.RateLimiter
	LocaleMatcher    *i18n.Matcher
	CursorSealer     *pagination.Sealer
	IAM              IAMPort
	IAMAvatarBaseURL string
	Notifications    *notifications.Module
	MeterProvider    metric.MeterProvider
	TracerProvider   trace.TracerProvider
	Logger           *slog.Logger
	Now              func() time.Time
	IsDev            bool
}

// CaptchaExtension pairs a ConnectRPC captcha verifier with the public client provider resolver
// so server enforcement and SiteMeta discovery cannot drift apart.
type CaptchaExtension struct {
	// Verifier validates captcha tokens on annotated customer-plane unary RPCs.
	Verifier rpckit.CaptchaVerifier
	// Providers resolves ordered public captcha provider descriptors exposed by SiteService.
	Providers func(context.Context) []sitepub.CaptchaProvider
}

// Overlay carries Phase-2 host extensions constructed once OSS core infrastructure and Notifications exist.
type Overlay struct {
	// IAM supplies optional IAM SPI hooks, admission middlewares, and identity providers.
	IAM iamspi.Extension
	// Modules supplies container-managed host modules implementing kernel/app registration interfaces.
	Modules []any
	// SiteEdition overrides the edition label reported by SiteService when non-empty.
	SiteEdition string
	// Captcha optionally enables human-verification enforcement and SiteMeta provider discovery.
	Captcha *CaptchaExtension
}

// Extension allows an optional host module to supply core dependencies and a Phase-2
// BuildOverlay factory without build tags or reverse module imports.
//
// Notifications inbox template packs, templates, categories, and preference channels must be supplied
// upfront so the notifications module is ready before BuildOverlay runs.
type Extension struct {
	// Role defaults to a combined business and connection host.
	Role app.Role
	// WorkspaceOperationsServer authenticates the dedicated worker on the connector.
	WorkspaceOperationsServer clientconnector.ServerConfig
	// WorkspaceForwarding supplies trusted peers and, on holders only, a listener.
	WorkspaceForwarding *workspacespi.Forwarding
	// Notifications supplies pre-core notification categories, inbox template packs, and preference channels.
	Notifications notifspi.Extension
	// AgentSession supplies model resolution and metering when constructing API services.
	AgentSession sessionspi.Extension
	// BuildOverlay constructs Phase-2 host modules and IAM/Site extensions once CoreRuntime is available.
	BuildOverlay func(rt CoreRuntime) Overlay
}

// Assembly holds the explicitly wired app.Container, HTTP routers, ConnectRPC service registrars,
// feature flags, transactional event publisher, and core OSS domain modules for API processes.
type Assembly struct {
	role              app.Role
	connectorServer   *httpkit.ManagedServer
	workspaceServer   *httpkit.ManagedServer
	Container         *app.Container
	PublicRouter      *httpkit.Router
	InternalRouter    *httpkit.Router
	PublicRegistrar   *rpckit.ServiceRegistrar
	InternalRegistrar *rpckit.ServiceRegistrar
	Publisher         events.Publisher
	FlagRegistry      *flags.Registry
	FlagStore         *flags.Store
	BreakerRegistry   *circuitbreaker.Registry
	LocaleMatcher     *i18n.Matcher
	CursorSealer      *pagination.Sealer
	Site              *site.Module
	IAM               *iam.Module
	Notifications     *notifications.Module
	AgentSession      *agentsession.Module
	Workspace         *workspace.Module
	// WorkspaceOperations is a direct port for the embedded agent worker only.
	WorkspaceOperations sessionpub.WorkspaceOperations
	meterProvider       metric.MeterProvider
	tracerProvider      trace.TracerProvider
}

// WorkerAssembly holds the unified River worker registry, registered domain event subscribers,
// and the underlying module container so worker entrypoints release container-owned resources cleanly on shutdown.
type WorkerAssembly struct {
	Registry         *jobs.Registry
	EventSubscribers *events.SubscriberRegistry
	container        *app.Container
}

// Assemble constructs all OSS core domain modules, app.Container, ConnectRPC registrars, HTTP routers,
// health probes, and River worker registry.
func Assemble(cfg APIConfig, deps InfraDeps) (*Assembly, error) {
	return AssembleWithExtension(cfg, deps, Extension{})
}

// AssembleStandalone constructs an API assembly for the standalone memoh-oss binary.
func AssembleStandalone(cfg StandaloneConfig, deps InfraDeps) (*Assembly, error) {
	if err := cfg.Workspace.Validate(); err != nil {
		return nil, err
	}
	deps.Workspace = &cfg.Workspace
	return AssembleWithExtension(cfg.ToAPIConfig(), deps, Extension{})
}

// AssembleWithExtension constructs the OSS core assembly, applies overlay hooks from ext via app.Container,
// mounts enabled planes, and verifies primary authentication availability.
func AssembleWithExtension(cfg APIConfig, deps InfraDeps, ext Extension) (*Assembly, error) {
	resolvedCfg, derivedKeys, err := cfg.resolveSecurityDefaultsWithDerived()
	if err != nil {
		return nil, err
	}
	logDerivedSecurityKeys(deps.Logger, "api", derivedKeys)

	planes, err := newAssemblyPlanes(resolvedCfg, deps, ext)
	if err != nil {
		return nil, err
	}
	wsCfg := workspace.DefaultConfig()
	if deps.Workspace != nil {
		wsCfg = *deps.Workspace
	}
	core, overlay, err := assembleCore(coreConfigs{
		agentMediaStorage:   resolvedCfg.AgentMediaStorage,
		role:                ext.Role,
		workspaceForwarding: ext.WorkspaceForwarding,
		internalRPC:         resolvedCfg.InternalRPC,
		security:            resolvedCfg.Security,
		notifications:       resolvedCfg.Notifications,
		llmRequests:         resolvedCfg.LLMRequests,
		workspace:           wsCfg,
		events:              resolvedCfg.Events,
		iam:                 resolvedCfg.IAM,
		i18n:                resolvedCfg.I18N,
		env:                 resolvedCfg.Env,
		requireCursorSealer: deps.Pool != nil,
		includeWorkers:      false,
	}, deps, ext)
	if err != nil {
		return nil, err
	}
	asm := buildAssembly(core, planes, deps)
	asm.role = ext.Role
	if ext.Role == app.RoleClientConnector {
		if err := asm.mountConnector(resolvedCfg, ext.WorkspaceOperationsServer, deps); err != nil {
			return nil, errors.Join(err, asm.Close())
		}
	} else if err := mountPublicHost(asm, resolvedCfg, core, planes, overlay, deps, ext); err != nil {
		return nil, errors.Join(err, asm.Close())
	}
	if ext.Role == app.RoleBusinessAPI {
		return asm, nil
	}
	if err := asm.startWorkspace(resolvedCfg.InternalRPC, deps); err != nil {
		return nil, errors.Join(err, asm.Close())
	}
	return asm, nil
}

func mountPublicHost(
	a *Assembly,
	cfg APIConfig,
	core coreAssembly,
	planes assemblyPlanes,
	overlay Overlay,
	deps InfraDeps,
	ext Extension,
) error {
	// Only a host offering registration and login needs a primary method.
	if err := configurePublicAuth(core.iam, planes.publicReg, overlay.Captcha); err != nil {
		return err
	}
	catalogRules, err := buildConnectorCatalogRuleLookup(planes.publicReg, ext, core.workspace != nil, core.agentSession != nil)
	if err != nil {
		return err
	}
	a.Site = buildSiteModule(cfg, core.iam, core.agentSession, core.localeMatcher,
		core.container, overlay, deps.Pool != nil, deps.MeterProvider, planes.publicReg, catalogRules)
	core.container.Add(a.Site)
	mountAssemblyPlanes(cfg, deps, core.container, core.topoSubscribers, planes)
	if ext.Role == app.RoleCombined {
		a.WorkspaceOperations = a.Workspace.WorkspaceOperations(a.AgentSession)
	}
	return nil
}

// AssembleWorkers builds the unified River worker registry and closable module container for worker entrypoints
// without instantiating HTTP routers or requiring API-only configuration sections.
func AssembleWorkers(deps InfraDeps) (*WorkerAssembly, error) {
	return AssembleWorkersWithExtension(deps, Extension{})
}

// AssembleWorkersWithExtension builds the unified River worker registry and closable module container,
// applying optional overlay hooks.
func AssembleWorkersWithExtension(deps InfraDeps, ext Extension) (*WorkerAssembly, error) {
	notifCfg := notifications.DefaultConfig()
	if deps.Notifications != nil {
		notifCfg = *deps.Notifications
	}
	var i18nCfg i18n.Config
	if deps.I18N != nil {
		i18nCfg = *deps.I18N
	}
	iamCfg := iam.DefaultConfig()
	if deps.IAM != nil {
		iamCfg = *deps.IAM
	}
	secCfg := DefaultSecurityConfig()
	if deps.Security != nil {
		var (
			derivedKeys []string
			secErr      error
		)
		secCfg, iamCfg, derivedKeys, secErr = deriveBaseSecuritySubkeys(*deps.Security, iamCfg)
		if secErr != nil {
			return nil, secErr
		}
		logDerivedSecurityKeys(deps.Logger, "worker", derivedKeys)
	}
	core, _, err := assembleCore(coreConfigs{
		security:       secCfg,
		notifications:  notifCfg,
		iam:            iamCfg,
		i18n:           i18nCfg,
		env:            deps.Env,
		includeWorkers: true,
	}, deps, ext)
	if err != nil {
		return nil, err
	}
	return &WorkerAssembly{
		Registry:         core.workers,
		EventSubscribers: core.subscribers,
		container:        core.container,
	}, nil
}

// BuildSiteConfig derives the standalone OSS site.Config from cfg (never exposing private backend SentryDSN).
func BuildSiteConfig(cfg APIConfig) site.Config {
	matcher := BuildLocaleMatcher(cfg.I18N)
	var webAuthnRPID string
	if cfg.IAM.WebAuthn.Enabled() {
		webAuthnRPID = strings.TrimSpace(cfg.IAM.WebAuthn.RPID)
	}
	return site.Config{
		Edition:                   site.DefaultEdition,
		Version:                   buildinfo.ServiceVersion(),
		CellID:                    cfg.CellID,
		DefaultLocale:             matcher.DefaultLocale(),
		SupportedLocales:          matcher.SupportedLocales(),
		OpenSignup:                cfg.IAM.Admission.OpenSignup,
		WaitlistEnabled:           false,
		AllowTenantInviteSignup:   cfg.IAM.Admission.AllowTenantInviteSignup,
		AuthMethods:               cfg.IAM.CustomerAuthMethods(),
		TenancyMode:               toSiteTenancyMode(cfg.IAM.Tenancy.Mode),
		RequireSignupConfirmation: cfg.IAM.Signup.RequireSignupConfirmation,
		RequiredLegalDocuments:    toSiteLegalDocuments(cfg.IAM.Signup.LegalDocuments()),
		OAuthProviderDisplayNames: cfg.IAM.CustomerOAuthProviderDisplayNames(),
		PrimaryAuthMethod:         strings.TrimSpace(cfg.IAM.PrimaryAuthMethod),
		WebAuthnRPID:              webAuthnRPID,
		ErrorTracking:             resolveSiteErrorTracking(cfg),
	}
}

// MeterProvider returns the OpenTelemetry MeterProvider wired into the assembly, if any.
func (a *Assembly) MeterProvider() metric.MeterProvider {
	if a == nil {
		return nil
	}
	return a.meterProvider
}

// TracerProvider returns the OpenTelemetry TracerProvider wired into the assembly, if any.
func (a *Assembly) TracerProvider() trace.TracerProvider {
	if a == nil {
		return nil
	}
	return a.tracerProvider
}

// RunBackground runs all registered BackgroundRunners in the assembly container concurrently until ctx is canceled.
func (a *Assembly) RunBackground(ctx context.Context) error {
	if a == nil || a.Container == nil {
		return nil
	}
	return a.Container.RunBackground(ctx)
}

// Close releases all assembly-owned resources in LIFO order through the module container.
func (a *Assembly) Close() error {
	if a == nil || a.Container == nil {
		return nil
	}
	return a.Container.Close()
}

// Close releases all worker assembly-owned resources in LIFO order through the module container.
func (w *WorkerAssembly) Close() error {
	if w == nil || w.container == nil {
		return nil
	}
	return w.container.Close()
}
