package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"slices"
	"strings"
	"uuid"

	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/otelconnect"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/trace"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/server/domains/agentsession"
	mcppub "github.com/felinics/memoh/v2/server/domains/agentsession/public/mcp"
	sessionspi "github.com/felinics/memoh/v2/server/domains/agentsession/spi"
	"github.com/felinics/memoh/v2/server/domains/iam"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/domains/notifications"
	"github.com/felinics/memoh/v2/server/domains/site"
	sitepub "github.com/felinics/memoh/v2/server/domains/site/public"
	"github.com/felinics/memoh/v2/server/domains/workspace"
	wsspi "github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/app"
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
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

type coreConfigs struct {
	role                app.Role
	workspaceForwarding *wsspi.Forwarding
	internalRPC         rpckit.ServerConfig
	security            SecurityConfig
	notifications       notifications.Config
	llmRequests         agentsession.Config
	agentMediaStorage   storage.StoreConfig
	workspace           workspace.Config
	events              events.Config
	iam                 iam.Config
	i18n                i18n.Config
	env                 string
	requireCursorSealer bool
	includeWorkers      bool
}

type coreInfra struct {
	systemReader db.SystemReadRunner
	globalReader db.GlobalReader
	limiter      redis.RateLimiter
}

type coreAssembly struct {
	container       *app.Container
	subscribers     *events.SubscriberRegistry
	topoSubscribers *events.SubscriberRegistry
	publisher       events.Publisher
	flags           flags.Evaluator
	flagStore       *flags.Store
	flagRegistry    *flags.Registry
	breakerRegistry *circuitbreaker.Registry
	localeMatcher   *i18n.Matcher
	cursorSealer    *pagination.Sealer
	notifications   *notifications.Module
	agentSession    *agentsession.Module
	workspace       *workspace.Module
	iam             *iam.Module
	workers         *jobs.Registry
}

type assemblyPlanes struct {
	publicRouter   *httpkit.Router
	internalRouter *httpkit.Router
	publicReg      *rpckit.ServiceRegistrar
	internalReg    *rpckit.ServiceRegistrar
}

type closerFunc func() error

func (fn closerFunc) Close() error {
	return fn()
}

func newAssemblyPlanes(cfg APIConfig, deps InfraDeps, ext Extension) (assemblyPlanes, error) {
	if err := ext.validateRole(cfg); err != nil {
		return assemblyPlanes{}, err
	}
	if ext.Role == app.RoleClientConnector {
		// Only the connector's registrar uses the worker credential. Holder
		// forwarding keeps the original internal RPC credential.
		cfg.InternalRPC.SharedSecret = ext.WorkspaceOperationsServer.SharedSecret
	}
	pubRouter, intRouter := newAssemblyRouters(
		cfg.InternalRPC.Enabled,
		deps.ReadyChecks,
	)
	pubReg, intReg, err := newAssemblyRegistrars(
		cfg,
		deps.MeterProvider,
		deps.TracerProvider,
	)
	if err != nil {
		return assemblyPlanes{}, err
	}
	return assemblyPlanes{
		publicRouter:   pubRouter,
		internalRouter: intRouter,
		publicReg:      pubReg,
		internalReg:    intReg,
	}, nil
}

func buildAssembly(core coreAssembly, planes assemblyPlanes, deps InfraDeps) *Assembly {
	return &Assembly{
		Container:         core.container,
		PublicRouter:      planes.publicRouter,
		InternalRouter:    planes.internalRouter,
		PublicRegistrar:   planes.publicReg,
		InternalRegistrar: planes.internalReg,
		Publisher:         core.publisher,
		FlagRegistry:      core.flagRegistry,
		FlagStore:         core.flagStore,
		BreakerRegistry:   core.breakerRegistry,
		LocaleMatcher:     core.localeMatcher,
		CursorSealer:      core.cursorSealer,
		IAM:               core.iam,
		Notifications:     core.notifications,
		AgentSession:      core.agentSession,
		Workspace:         core.workspace,
		meterProvider:     deps.MeterProvider,
		tracerProvider:    deps.TracerProvider,
	}
}

func newAssemblyRouters(
	internalEnabled bool,
	readyChecks []httpkit.ReadinessCheck,
) (*httpkit.Router, *httpkit.Router) {
	publicRouter := httpkit.NewRouter()
	publicRouter.RegisterProbes(readyChecks...)

	var internalRouter *httpkit.Router
	if internalEnabled {
		internalRouter = httpkit.NewRouter()
		internalRouter.RegisterProbes(readyChecks...)
	}
	return publicRouter, internalRouter
}

func newAssemblyRegistrars(
	cfg APIConfig,
	mp metric.MeterProvider,
	tp trace.TracerProvider,
) (*rpckit.ServiceRegistrar, *rpckit.ServiceRegistrar, error) {
	pubOTel, err := rpckit.NewMetricsOnlyOTelInterceptor(metricsOTelOptions(mp)...)
	if err != nil {
		return nil, nil, fmt.Errorf("bootstrap: create public OTel interceptor: %w", err)
	}
	publicReg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
	publicReg.SetOTelInterceptor(pubOTel)
	publicReg.UseBeforeAuth(rpckit.RequireValidExplicitBearer())
	applyRegistrarMaxBodyBytes(publicReg, cfg.PublicHTTP.MaxBodyBytes)

	var internalReg *rpckit.ServiceRegistrar
	if cfg.InternalRPC.Enabled {
		internalReg, err = newInternalRegistrar(cfg.InternalRPC, mp, tp)
	}
	return publicReg, internalReg, err
}

func configurePublicAuth(iamMod *iam.Module, reg *rpckit.ServiceRegistrar, captcha *CaptchaExtension) error {
	if err := iamMod.ValidatePrimaryAuth(); err != nil {
		return err
	}
	if captcha == nil {
		return nil
	}
	if captcha.Verifier == nil || captcha.Providers == nil {
		return errors.New("bootstrap: Overlay.Captcha requires both Verifier and Providers")
	}
	reg.SetCaptchaVerifier(captcha.Verifier)
	return nil
}

func newInternalRegistrar(cfg rpckit.ServerConfig, mp metric.MeterProvider, tp trace.TracerProvider) (*rpckit.ServiceRegistrar, error) {
	otel, err := rpckit.NewOTelInterceptor(true, internalOTelOptions(mp, tp)...)
	if err != nil {
		return nil, fmt.Errorf("bootstrap: create internal OTel interceptor: %w", err)
	}
	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_INTERNAL)
	reg.SetOTelInterceptor(otel)
	reg.UseBeforeAuth(rpckit.NewInternalServerInterceptor(cfg.SharedSecret))
	applyRegistrarMaxBodyBytes(reg, cfg.HTTP.MaxBodyBytes)
	return reg, nil
}

func (a *Assembly) startWorkspace(cfg rpckit.ServerConfig, deps InfraDeps) error {
	if listener := a.Workspace.InternalListener(); listener != nil {
		server, err := newWorkspaceServer(cfg, deps, a.Workspace, listener)
		if err != nil {
			return err
		}
		a.workspaceServer = server
	}
	return nil
}

// The host's pre-bound listener serves only holder RPCs. Event ingress and
// reflection retain their original address, transport and trust set.
func newWorkspaceServer(cfg rpckit.ServerConfig, deps InfraDeps, mod *workspace.Module, listener net.Listener) (*httpkit.ManagedServer, error) {
	reg, err := newInternalRegistrar(cfg, deps.MeterProvider, deps.TracerProvider)
	if err != nil {
		return nil, err
	}
	router := mod.ForwardingHandler(reg)
	if err = reg.ValidateAllAnnotated(); err != nil {
		return nil, err
	}
	httpCfg := cfg.HTTP
	httpCfg.Addr = listener.Addr().String()
	httpCfg.GRPCReflectionEnabled = false
	handler := httpkit.InternalEdgeMiddleware(router, deps.Logger)
	serverCfg := httpCfg
	serverCfg.MaxBodyBytes = 0
	wrapped := wrapForwardingHandler(handler, httpCfg.MaxBodyBytes)
	srv := httpkit.NewHTTPServer(serverCfg, wrapped, false)
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(true)
	srv.Protocols = &protocols
	return &httpkit.ManagedServer{Name: "workspace_forwarding", Config: httpCfg, Listener: listener, Server: srv}, nil
}

func applyRegistrarMaxBodyBytes(reg *rpckit.ServiceRegistrar, maxBodyBytes int64) {
	if reg == nil || maxBodyBytes <= 0 {
		return
	}
	if maxBodyBytes > math.MaxInt {
		maxBodyBytes = math.MaxInt
	}
	reg.UseHTTPOptions(connecthttp.WithReadMaxBytes(int(maxBodyBytes)))
}

func mountAssemblyPlanes(
	cfg APIConfig,
	deps InfraDeps,
	container *app.Container,
	topoSubs *events.SubscriberRegistry,
	planes assemblyPlanes,
) {
	container.MountPublic(planes.publicReg, planes.publicRouter)
	if cfg.InternalRPC.Enabled {
		ingressPeers := cfg.Events.IngressPeers
		if len(ingressPeers) == 0 && deps.Events != nil {
			ingressPeers = deps.Events.IngressPeers
		}
		container.Add(events.NewIngressHandler(
			deps.Enqueuer,
			ingressPeers,
			events.WithIngressTopology(topoSubs),
			events.WithIngressClock(deps.Now),
			events.WithIngressLogger(deps.Logger),
			events.WithIngressMeterProvider(deps.MeterProvider),
		))
		container.MountInternal(planes.internalReg, planes.internalRouter)
	}
}

func metricsOTelOptions(mp metric.MeterProvider) []otelconnect.Option {
	if mp == nil {
		return nil
	}
	return []otelconnect.Option{otelconnect.WithMeterProvider(mp)}
}

func internalOTelOptions(mp metric.MeterProvider, tp trace.TracerProvider) []otelconnect.Option {
	var opts []otelconnect.Option
	if mp != nil {
		opts = append(opts, otelconnect.WithMeterProvider(mp))
	}
	if tp != nil {
		opts = append(opts, otelconnect.WithTracerProvider(tp))
	}
	return opts
}

func resolveOptionalCursorSealer(cfgs coreConfigs, deps InfraDeps) (*pagination.Sealer, error) {
	if deps.CursorSealer == nil && !cfgs.security.PaginationCursor.IsConfigured() && !cfgs.requireCursorSealer {
		return nil, nil //nolint:nilnil // Pagination cursor sealer is optional unless explicitly configured or required.
	}
	return resolveCursorSealer(cfgs.security, deps)
}

// agentSessionDependencies gives every host role both workspace checks. The connector
// runs managed commands for members who are not logged in to it.
func agentSessionDependencies(cfgs coreConfigs, deps InfraDeps, cursorSealer *pagination.Sealer, ext sessionspi.Extension, workspaceMod *workspace.Module) agentsession.Dependencies {
	sessionDeps := agentsession.Dependencies{
		Role:           cfgs.role,
		CursorSealer:   cursorSealer,
		MeterProvider:  deps.MeterProvider,
		TracerProvider: deps.TracerProvider,
		Logger:         deps.Logger,
		Now:            deps.Now,
		Redis:          deps.Redis,
		MediaStorage:   deps.AgentMediaStorage,
		Extension:      ext,
	}
	deps.bindOperatorDatabases(&sessionDeps)
	if workspaceMod != nil {
		sessionDeps.ACPBridge = workspaceMod
		sessionDeps.ACPEnvDirectory = workspaceMod
		sessionDeps.CheckWorkspaceBinding = workspaceMod.CheckWorkspaceBinding
		sessionDeps.CheckMemberWorkspaceBinding = workspaceMod.CheckMemberWorkspaceBinding
	}
	if deps.AgentWakeup != nil {
		sessionDeps.WakeupConfig = *deps.AgentWakeup
	}
	return sessionDeps
}

func buildAgentSession(cfgs coreConfigs, deps InfraDeps, cursorSealer *pagination.Sealer, ext sessionspi.Extension, workspaceMod *workspace.Module) (*agentsession.Module, error) {
	sessionDeps := agentSessionDependencies(cfgs, deps, cursorSealer, ext, workspaceMod)
	mod, err := assembleAgentSession(cfgs.llmRequests, sessionDeps, nil, deps.DisableAgentWakeup)
	if err != nil {
		return nil, err
	}
	if asks := mod.ManagedAsks(); asks != nil {
		workspaceMod.SetManagedAsks(asks)
	}
	return mod, nil
}

// Bind the primary and optional dedicated agent events database pools for
// customer and managed session operators across combined and split hosts.
func (deps InfraDeps) bindOperatorDatabases(session *agentsession.Dependencies) {
	session.Pool = deps.Pool
	session.AgentEventsPool = deps.AgentEventsPool
	session.AcceptNewDynamicWaits = deps.AcceptNewDynamicWaits
}

// wakeupConfigForValidation fills omitted zero defaults while preserving negative
// inputs (and explicit worker overrides) so WakeupConfig.Validate rejects them.
func wakeupConfigForValidation(raw agentsession.WakeupConfig, worker *AgentWorkerSettings) agentsession.WakeupConfig {
	wakeup := raw.Normalized()
	if raw.WakeupWorkers < 0 {
		wakeup.WakeupWorkers = raw.WakeupWorkers
	}
	if raw.MaxActiveTurns < 0 {
		wakeup.MaxActiveTurns = raw.MaxActiveTurns
	}
	if raw.WakeupTimeout < 0 {
		wakeup.WakeupTimeout = raw.WakeupTimeout
	}
	if raw.WakeupMaxAttempts < 0 {
		wakeup.WakeupMaxAttempts = raw.WakeupMaxAttempts
	}
	if raw.TurnHandoffTimeout < 0 {
		wakeup.TurnHandoffTimeout = raw.TurnHandoffTimeout
	}
	if worker != nil {
		if worker.WakeupMaxAttempts != nil {
			wakeup.WakeupMaxAttempts = *worker.WakeupMaxAttempts
		}
		wakeup.TurnHandoffTimeout = raw.TurnHandoffTimeout
	}
	return wakeup
}

func assembleAgentSession(cfg agentsession.Config, deps agentsession.Dependencies, worker *AgentWorkerSettings, disableWakeup bool) (*agentsession.Module, error) {
	if worker != nil {
		deps.Worker = true
		deps.WakeupConfig = worker.WakeupConfig()
	}
	// Validate a copy so an omitted attempt count still inherits the producer budget in New.
	wakeup := wakeupConfigForValidation(deps.WakeupConfig, worker)
	var conflictErr error
	if !disableWakeup {
		conflictErr = validateWakeupAttemptConflict(cfg.WakeupMaxAttempts, deps.WakeupConfig.WakeupMaxAttempts)
	}
	if err := errors.Join(wakeup.Validate(), cfg.ValidateWakeupMaxAttempts(), conflictErr); err != nil {
		return nil, fmt.Errorf("bootstrap: invalid agent wakeup config: %w", err)
	}
	if !disableWakeup && deps.Pool != nil && deps.Redis.Enabled() {
		enqueuer, err := jobs.NewEnqueuer(deps.Pool, jobs.WithSchema(wakeup.WakeupRiverSchema))
		if err != nil {
			if deps.Worker {
				return nil, fmt.Errorf("bootstrap: create agent worker wakeup enqueuer: %w", err)
			}
			return nil, fmt.Errorf("bootstrap: create session wakeup enqueuer: %w", err)
		}
		deps.WakeupEnqueuer = enqueuer
	}
	return agentsession.New(cfg, deps), nil
}

func assembleCore(cfgs coreConfigs, deps InfraDeps, ext Extension) (coreAssembly, Overlay, error) {
	if err := hardenCorePools(cfgs, deps); err != nil {
		return coreAssembly{}, Overlay{}, err
	}
	cursorSealer, err := resolveOptionalCursorSealer(cfgs, deps)
	if err != nil {
		return coreAssembly{}, Overlay{}, err
	}
	infra := resolveCoreInfra(deps)
	txPublisher, publisher := initCoreEventPublisher(deps)
	flagReg, ownsFlagReg, flagStore, flagEval := initCoreFlags(deps)
	breakerReg, ownsBreakerReg := initCoreBreakers(deps, flagEval)
	localeMatcher := BuildLocaleMatcher(cfgs.i18n)
	notifMod, workspaceMod, sessionMod, iamMod, overlay, closeStores, err := buildCoreDomainModules(
		cfgs, deps, ext, infra, publisher, flagReg, flagStore, flagEval, breakerReg, localeMatcher, cursorSealer,
	)
	if err != nil {
		return coreAssembly{}, Overlay{}, err
	}

	container, err := assembleCoreContainer(deps, flagReg, ownsFlagReg, breakerReg, ownsBreakerReg, closeStores, notifMod, sessionMod, workspaceMod, iamMod, overlay)
	if err != nil {
		return coreAssembly{}, Overlay{}, err
	}
	core := coreAssembly{
		container: container, publisher: publisher, flags: flagEval,
		flagStore: flagStore, flagRegistry: flagReg, breakerRegistry: breakerReg, localeMatcher: localeMatcher,
		cursorSealer: cursorSealer, notifications: notifMod, agentSession: sessionMod, workspace: workspaceMod, iam: iamMod,
	}
	if err := core.bindEvents(cfgs, deps, txPublisher); err != nil {
		_ = container.Close()
		return coreAssembly{}, Overlay{}, err
	}
	return core, overlay, nil
}

func buildCoreDomainModules(
	cfgs coreConfigs,
	deps InfraDeps,
	ext Extension,
	infra coreInfra,
	publisher events.Publisher,
	flagReg *flags.Registry,
	flagStore *flags.Store,
	flagEval flags.Evaluator,
	breakerReg *circuitbreaker.Registry,
	localeMatcher *i18n.Matcher,
	cursorSealer *pagination.Sealer,
) (*notifications.Module, *workspace.Module, *agentsession.Module, *iam.Module, Overlay, func() error, error) {
	liveIAM := &liveIAMPort{}
	iamAvatarStorage, closeIAMAvatarStorage, err := resolveIAMAvatarStorage(cfgs.iam, deps)
	if err != nil {
		return nil, nil, nil, nil, Overlay{}, nil, err
	}
	var closeMedia func() error
	deps.AgentMediaStorage, closeMedia, err = resolveAgentMediaStorage(cfgs.agentMediaStorage, cfgs.env, cfgs.security, deps.AgentMediaStorage, deps.MeterProvider, deps.TracerProvider)
	closeStores := storeCleanup(closeMedia, closeIAMAvatarStorage)
	if err != nil {
		return nil, nil, nil, nil, Overlay{}, nil, errors.Join(err, closeStores())
	}
	notifMod := notifications.New(cfgs.notifications, notifications.Dependencies{
		Pool: deps.Pool, WorkerPool: deps.WorkerPool, LocaleMatcher: localeMatcher, CursorSealer: cursorSealer,
		MeterProvider: deps.MeterProvider, Logger: deps.Logger, Now: deps.Now,
		Users: liveIAM, Tenants: liveIAM, Extension: ext.Notifications,
	})
	var workspaceMod *workspace.Module
	var sessionMod *agentsession.Module
	if !cfgs.includeWorkers {
		deps.SystemReader = infra.systemReader
		deps.GlobalReader = infra.globalReader
		workspaceMod, err = resolveWorkspaceModule(cfgs, deps, liveIAM, liveIAM, publisher, cursorSealer)
	}
	if err == nil && workspaceMod != nil {
		sessionMod, err = buildAgentSession(cfgs, deps, cursorSealer, ext.AgentSession, workspaceMod)
		if err != nil {
			err = errors.Join(err, workspaceMod.Close())
		}
	}
	if err != nil {
		return nil, nil, nil, nil, Overlay{}, nil, errors.Join(err, closeStores())
	}
	overlay := resolveCoreExtension(ext, CoreRuntime{
		Pool: deps.Pool, SystemReader: infra.systemReader, GlobalReader: infra.globalReader,
		WorkerPool: deps.WorkerPool, Events: publisher,
		Jobs: deps.Enqueuer, Flags: flagEval, FlagRegistry: flagReg, FlagStore: flagStore,
		BreakerRegistry: breakerReg, Redis: deps.Redis, Limiter: infra.limiter,
		LocaleMatcher: localeMatcher, CursorSealer: cursorSealer, IAM: liveIAM,
		IAMAvatarBaseURL: resolveIAMAvatarBaseURL(cfgs.iam, iamAvatarStorage), Notifications: notifMod,
		MeterProvider: deps.MeterProvider, TracerProvider: deps.TracerProvider, Logger: deps.Logger,
		Now: deps.Now, IsDev: IsDevEnv(cfgs.env),
	})
	iamMod := buildIAMModule(cfgs.iam, deps, infra, iamAvatarStorage, publisher, flagEval, localeMatcher, cursorSealer, notifMod, sessionMod, workspaceMod, overlay)
	liveIAM.mod = iamMod
	wireNativeSessionModules(iamMod, workspaceMod)
	return notifMod, workspaceMod, sessionMod, iamMod, overlay, closeStores, nil
}

// Both roles need publisher topology, but only a worker registers consumers.
func (core *coreAssembly) bindEvents(cfgs coreConfigs, deps InfraDeps, publisher *events.TxPublisher) error {
	if !cfgs.includeWorkers && cfgs.role != app.RoleClientConnector && core.iam != nil && core.workspace != nil {
		core.container.Add(portalReaper{
			sessions:  core.iam.ReapExpiredPendingConfirmations,
			approvals: core.workspace.ReapExpiredPortalApprovals,
			logger:    deps.Logger,
		})
	}
	if cfgs.includeWorkers {
		// Relay execution notifications without running turns on the shared worker.
		var wakeupCfg agentsession.WakeupConfig
		if deps.AgentWakeup != nil {
			wakeupCfg = *deps.AgentWakeup
		}
		core.container.Add(agentsession.NewExecutionWaitSubscriber(agentsession.Dependencies{
			Pool:            deps.Pool,
			AgentEventsPool: deps.AgentEventsPool,
			WakeupConfig:    wakeupCfg,
			Logger:          deps.Logger,
			MeterProvider:   deps.MeterProvider,
			Now:             deps.Now,
		}))
		var err error
		core.subscribers, core.workers, err = wireSubscribersAndWorkers(deps, core.container)
		if err != nil {
			return err
		}
	}
	core.topoSubscribers = bindPublisherTopology(publisher, cfgs.events, deps, core.container, core.subscribers)
	return nil
}

// Retention needs a worker pool for both the system read and the tenant delete.
// Only the API can settle unclaimed registrations and publish their results.
func resolveWorkspaceModule(cfgs coreConfigs, deps InfraDeps, tenants wsspi.TenantReader, credentials iampub.MemberCredentialChecker, publisher events.Publisher, cursorSealer *pagination.Sealer) (*workspace.Module, error) {
	keyring, err := cfgs.security.WorkspaceForwarding.BuildKeyring()
	if err != nil {
		return nil, fmt.Errorf("bootstrap: build workspace forwarding keyring: %w", err)
	}
	publicBaseURL := strings.TrimSpace(cfgs.iam.PublicBaseURL)
	if publicBaseURL == "" {
		publicBaseURL = iam.DefaultConfig().PublicBaseURL
	}
	return workspace.New(cfgs.workspace, workspace.Dependencies{
		Role:       cfgs.role,
		Forwarding: cfgs.workspaceForwarding, Redis: deps.Redis, Workload: cfgs.internalRPC.SharedSecret,
		Pool: deps.Pool, SystemReader: deps.SystemReader, GlobalReader: deps.GlobalReader, Tenants: tenants, Credentials: credentials,
		CredentialEnvironment: cfgs.iam.CredentialEnvironment, PublicBaseURL: publicBaseURL, Events: publisher,
		Keyring: keyring, CursorSealer: cursorSealer, Logger: deps.Logger, Now: deps.Now,
	})
}

func bindPublisherTopology(
	txPub *events.TxPublisher,
	cfgEvents events.Config,
	deps InfraDeps,
	container *app.Container,
	eventSubscribers *events.SubscriberRegistry,
) *events.SubscriberRegistry {
	if txPub == nil {
		return eventSubscribers
	}
	eventsCfg := cfgEvents.Resolve()
	if deps.Events != nil {
		eventsCfg = deps.Events.Resolve()
	}
	topoSubs := eventSubscribers
	if topoSubs == nil {
		topoSubs = events.NewSubscriberRegistry()
		container.RegisterEventSubscribers(topoSubs)
	}
	txPub.SetTopology(topoSubs, eventsCfg.Peers)
	return topoSubs
}

func assembleCoreContainer(
	deps InfraDeps,
	flagReg *flags.Registry,
	ownsFlagReg bool,
	breakerReg *circuitbreaker.Registry,
	ownsBreakerReg bool,
	closeStores func() error,
	notifMod *notifications.Module,
	sessionMod *agentsession.Module,
	workspaceMod *workspace.Module,
	iamMod *iam.Module,
	overlay Overlay,
) (*app.Container, error) {
	container := app.NewContainer(app.WithLogger(deps.Logger))
	if ownsBreakerReg {
		container.Add(breakerReg)
	}
	if closeStores != nil {
		container.Add(closerFunc(closeStores))
	}
	if notifMod != nil {
		container.Add(notifMod)
	}
	if sessionMod != nil {
		container.Add(sessionMod)
	}
	if workspaceMod != nil {
		container.Add(workspaceMod)
	}
	if iamMod != nil {
		container.Add(iamMod)
	}
	container.Add(overlay.Modules...)

	if err := registerAllFlags(flagReg, ownsFlagReg, container); err != nil {
		_ = container.Close()
		return nil, err
	}
	if err := registerAllBreakers(breakerReg, ownsBreakerReg, container); err != nil {
		_ = container.Close()
		return nil, err
	}
	if err := validateResilienceLinks(flagReg, breakerReg); err != nil {
		_ = container.Close()
		return nil, err
	}
	return container, nil
}

func hardenCorePools(cfgs coreConfigs, deps InfraDeps) error {
	extraGUCs := DefaultExtraResetGUCs()
	for _, pool := range []*db.Pool{deps.Pool, deps.WorkerPool} {
		if pool == nil {
			continue
		}
		if err := pool.RegisterExtraResetGUCs(extraGUCs...); err != nil {
			return fmt.Errorf("bootstrap: register OSS extra reset GUCs: %w", err)
		}
	}
	if !IsDevEnv(cfgs.env) && cfgs.iam.Tenancy.Mode == iampub.TenancyModeMulti && deps.Pool != nil && deps.Pool.RawPool() != nil {
		if err := deps.Pool.EnforceTenantPoolRLS(); err != nil {
			return fmt.Errorf("bootstrap: non-dev multi_tenant RLS enforcement check failed: %w", err)
		}
	}
	return nil
}

func resolveCursorSealer(sec SecurityConfig, deps InfraDeps) (*pagination.Sealer, error) {
	if deps.CursorSealer != nil {
		return deps.CursorSealer, nil
	}
	if sec.PaginationCursor.IsConfigured() {
		sealer, err := sec.PaginationCursor.BuildSealer()
		if err != nil {
			return nil, fmt.Errorf("bootstrap: build pagination cursor sealer: %w", err)
		}
		return sealer, nil
	}
	return nil, errors.New("bootstrap: security.pagination_cursor or security.secret_key is required for live pagination cursor sealing")
}

func resolveCoreInfra(deps InfraDeps) coreInfra {
	var out coreInfra
	if deps.SystemReader != nil {
		out.systemReader = deps.SystemReader
	} else if deps.WorkerPool != nil {
		out.systemReader = deps.WorkerPool
	}
	out.globalReader = deps.GlobalReader
	switch {
	case deps.Limiter != nil:
		out.limiter = deps.Limiter
	case deps.Redis.Enabled():
		out.limiter = redis.NewRateLimiterWithMeterProvider(deps.Redis, deps.MeterProvider)
	default:
		out.limiter = redis.NewMemoryRateLimiterWithMeterProvider(deps.MeterProvider)
		if deps.Logger != nil {
			deps.Logger.Info("bootstrap_rate_limiter_fallback",
				slog.String("redis_mode", "in_memory_fallback"),
			)
		}
	}
	return out
}

func initCoreEventPublisher(deps InfraDeps) (*events.TxPublisher, events.Publisher) {
	if deps.Pool == nil && deps.WorkerPool == nil && deps.Enqueuer == nil {
		return nil, nil
	}
	pubOpts := []events.PublisherOption{events.WithPublisherMeterProvider(deps.MeterProvider)}
	if deps.Now != nil {
		pubOpts = append(pubOpts, events.WithPublisherClock(deps.Now))
	}
	txPub := events.NewTxPublisher(deps.Enqueuer, pubOpts...)
	return txPub, txPub
}

func initCoreFlags(deps InfraDeps) (*flags.Registry, bool, *flags.Store, flags.Evaluator) {
	owns := false
	flagReg := deps.FlagRegistry
	flagStore := deps.FlagStore
	if flagStore != nil && flagReg == nil {
		flagReg = flagStore.Registry()
	}
	if flagReg == nil {
		flagReg = flags.NewRegistry()
		owns = true
	}
	flagEval := deps.Flags
	if flagEval == nil && flagStore != nil {
		flagEval = flagStore
	}
	if flagEval == nil {
		flagStore = flags.NewStoreWithRegistry(flagReg, nil, nil, nil)
		flagEval = flagStore
	}
	return flagReg, owns, flagStore, flagEval
}

func initCoreBreakers(deps InfraDeps, flagEval flags.Evaluator) (*circuitbreaker.Registry, bool) {
	owns := false
	reg := deps.BreakerRegistry
	if reg == nil {
		reg = circuitbreaker.NewRegistry(
			circuitbreaker.WithMeterProvider(deps.MeterProvider),
			circuitbreaker.WithLogger(deps.Logger),
			circuitbreaker.WithClock(deps.Now),
		)
		owns = true
	}
	if (owns || deps.Flags != nil || deps.FlagStore != nil) && flagEval != nil {
		reg.BindKillSwitchChecker(func(ctx context.Context, key string) bool {
			return flagEval.IsKillSwitchActive(ctx, key, uuid.Nil())
		})
	}
	return reg, owns
}

func resolveIAMAvatarBaseURL(cfg iam.Config, store storage.Store) string {
	if store == nil {
		return ""
	}
	publicBaseURL := strings.TrimSpace(cfg.PublicBaseURL)
	if publicBaseURL == "" {
		publicBaseURL = iam.DefaultConfig().PublicBaseURL
	}
	return iampub.AvatarBaseURL(publicBaseURL, cfg.AvatarStorage.NormalizedPublicBaseURL())
}

func resolveIAMAvatarStorage(cfg iam.Config, deps InfraDeps) (storage.Store, func() error, error) {
	if deps.IAMAvatarStorage != nil {
		return deps.IAMAvatarStorage, nil, nil
	}
	var opts []storage.Option
	if deps.MeterProvider != nil {
		opts = append(opts, storage.WithMeterProvider(deps.MeterProvider))
	}
	if deps.TracerProvider != nil {
		opts = append(opts, storage.WithTracerProvider(deps.TracerProvider))
	}
	store, closeStore, err := storage.NewOptionalStore(cfg.AvatarStorage, opts...)
	if err != nil {
		return nil, nil, fmt.Errorf("bootstrap: init iam avatar storage: %w", err)
	}
	return store, closeStore, nil
}

func buildIAMModule(
	cfg iam.Config,
	deps InfraDeps,
	infra coreInfra,
	avatarStorage storage.Store,
	publisher events.Publisher,
	flagEval flags.Evaluator,
	localeMatcher *i18n.Matcher,
	cursorSealer *pagination.Sealer,
	notifMod *notifications.Module,
	sessionMod *agentsession.Module,
	workspaceMod *workspace.Module,
	overlay Overlay,
) *iam.Module {
	roleContainer := app.NewContainer()
	if notifMod != nil {
		roleContainer.Add(notifMod)
	}
	if sessionMod != nil {
		roleContainer.Add(sessionMod)
	}
	if workspaceMod != nil {
		roleContainer.Add(workspaceMod)
	}
	roleContainer.Add(overlay.Modules...)

	contributors := make([]iamspi.PermissionContributor, 0, len(overlay.IAM.PermissionContributors)+1)
	contributors = append(contributors, iamspi.FromRolePermissionSet(roleContainer.RolePermissions()))
	contributors = append(contributors, overlay.IAM.PermissionContributors...)

	iamExt := overlay.IAM
	iamExt.PermissionContributors = contributors
	attachWorkspaceNativeHooks(&iamExt, workspaceMod)

	return iam.New(cfg, iam.Dependencies{
		Pool:           deps.Pool,
		SystemReader:   infra.systemReader,
		GlobalReader:   infra.globalReader,
		Events:         publisher,
		Jobs:           deps.Enqueuer,
		Flags:          flagEval,
		Redis:          deps.Redis,
		AvatarStorage:  avatarStorage,
		Limiter:        infra.limiter,
		LocaleMatcher:  localeMatcher,
		CursorSealer:   cursorSealer,
		MeterProvider:  deps.MeterProvider,
		TracerProvider: deps.TracerProvider,
		Logger:         deps.Logger,
		Now:            deps.Now,
		Extension:      iamExt,
	})
}

func registerAllFlags(flagReg *flags.Registry, ownsFlagReg bool, container *app.Container) error {
	if ownsFlagReg {
		if err := container.RegisterFlags(flagReg); err != nil {
			return fmt.Errorf("bootstrap: register module flags: %w", err)
		}
		return nil
	}
	// Shared caller-injected FlagRegistry (e.g., all-in-one API + Worker sharing one FlagStore):
	// stage definitions first to enforce intra-assembly uniqueness and validation, then merge missing keys
	// and propagate static config locks.
	staging := flags.NewRegistry()
	if err := container.RegisterFlags(staging); err != nil {
		return fmt.Errorf("bootstrap: register module flags: %w", err)
	}
	return mergeStagedFlags(flagReg, staging)
}

func mergeStagedFlags(dst, staging *flags.Registry) error {
	for _, def := range staging.KillSwitchDefinitions() {
		if _, exists := dst.LookupKillSwitch(def.Key); !exists {
			if err := dst.RegisterKillSwitches(def); err != nil {
				return fmt.Errorf("bootstrap: merge shared kill switch %q: %w", def.Key, err)
			}
		}
		if staging.IsKillSwitchForcedByConfig(def.Key) {
			if err := dst.SetKillSwitchForcedByConfig(def.Key, true); err != nil {
				return fmt.Errorf("bootstrap: merge shared kill switch config lock %q: %w", def.Key, err)
			}
		}
	}
	for _, def := range staging.ReleaseDefinitions() {
		if _, exists := dst.LookupRelease(def.Key); exists {
			continue
		}
		if err := dst.RegisterReleases(def); err != nil {
			return fmt.Errorf("bootstrap: merge shared release flag %q: %w", def.Key, err)
		}
	}
	return nil
}

func registerAllBreakers(breakerReg *circuitbreaker.Registry, ownsBreakerReg bool, container *app.Container) error {
	if ownsBreakerReg {
		if err := container.RegisterCircuitBreakers(breakerReg); err != nil {
			return fmt.Errorf("bootstrap: register module circuit breakers: %w", err)
		}
		return nil
	}
	// Shared caller-injected BreakerRegistry (e.g., all-in-one API + Worker sharing one gauge registry):
	// stage definitions first to enforce intra-assembly uniqueness and validation, then merge missing keys.
	staging := circuitbreaker.NewRegistry(circuitbreaker.WithMeterProvider(metricnoop.NewMeterProvider()))
	if err := container.RegisterCircuitBreakers(staging); err != nil {
		return fmt.Errorf("bootstrap: register module circuit breakers: %w", err)
	}
	for _, def := range staging.Definitions() {
		if _, exists := breakerReg.Lookup(def.Key); exists {
			continue
		}
		if err := breakerReg.Register(def); err != nil {
			return fmt.Errorf("bootstrap: merge shared circuit breaker %q: %w", def.Key, err)
		}
	}
	return nil
}

func validateResilienceLinks(flagReg *flags.Registry, breakerReg *circuitbreaker.Registry) error {
	var errs []error
	if flagReg != nil {
		for _, ks := range flagReg.KillSwitchDefinitions() {
			if ks.LinkedBreakerKey == "" {
				continue
			}
			cb, ok := breakerReg.Lookup(ks.LinkedBreakerKey)
			if !ok {
				errs = append(errs, fmt.Errorf("bootstrap: kill switch %q links unregistered circuit breaker %q", ks.Key, ks.LinkedBreakerKey))
				continue
			}
			if cb.LinkedKillSwitchKey != ks.Key {
				errs = append(errs, fmt.Errorf("bootstrap: kill switch %q links circuit breaker %q, but breaker links %q", ks.Key, ks.LinkedBreakerKey, cb.LinkedKillSwitchKey))
			}
		}
	}
	if breakerReg != nil {
		for _, cb := range breakerReg.Definitions() {
			if cb.LinkedKillSwitchKey == "" {
				continue
			}
			ks, ok := flagReg.LookupKillSwitch(cb.LinkedKillSwitchKey)
			if !ok {
				errs = append(errs, fmt.Errorf("bootstrap: circuit breaker %q links unregistered kill switch %q", cb.Key, cb.LinkedKillSwitchKey))
				continue
			}
			if ks.LinkedBreakerKey != cb.Key {
				errs = append(errs, fmt.Errorf("bootstrap: circuit breaker %q links kill switch %q, but kill switch links %q", cb.Key, cb.LinkedKillSwitchKey, ks.LinkedBreakerKey))
			}
		}
	}
	return errors.Join(errs...)
}

func wireSubscribersAndWorkers(
	deps InfraDeps,
	container *app.Container,
) (*events.SubscriberRegistry, *jobs.Registry, error) {
	eventsCfg := events.DefaultConfig()
	if deps.Events != nil {
		eventsCfg = deps.Events.Resolve()
	}
	eventSubscribers := events.NewSubscriberRegistry(
		events.WithSubscriberMeterProvider(deps.MeterProvider),
		events.WithSubscriberTracerProvider(deps.TracerProvider),
		events.WithInboxSchema(eventsCfg.InboxSchema),
	)
	container.RegisterEventSubscribers(eventSubscribers)

	workers, err := newCoreWorkerRegistry(deps, eventsCfg, eventSubscribers)
	if err != nil {
		return nil, nil, err
	}
	container.RegisterWorkers(workers)
	return eventSubscribers, workers, nil
}

func newCoreWorkerRegistry(
	deps InfraDeps,
	eventsCfg events.Config,
	subscribers *events.SubscriberRegistry,
) (*jobs.Registry, error) {
	workers := jobs.NewRegistry()
	if deps.Logger != nil {
		workers.SetLogger(deps.Logger)
	}
	if deps.MeterProvider != nil {
		workers.SetMeterProvider(deps.MeterProvider)
	}
	stdQueues := app.RegisterStandardQueues(workers)
	peerTransports, err := buildEventPeerTransports(deps, eventsCfg)
	if err != nil {
		return nil, err
	}
	registerCoreEventWorkers(workers, stdQueues, deps, eventsCfg, subscribers, peerTransports)
	return workers, nil
}

func registerCoreEventWorkers(
	workers *jobs.Registry,
	stdQueues app.StandardQueues,
	deps InfraDeps,
	eventsCfg events.Config,
	subscribers *events.SubscriberRegistry,
	peerTransports map[string]events.EventTransport,
) {
	deliverTimeout := eventsCfg.DeliverTimeout
	if deliverTimeout <= 0 {
		deliverTimeout = events.DefaultDeliverTimeout
	}
	var transactor db.Transactor
	if deps.WorkerPool != nil {
		transactor = deps.WorkerPool
	} else if deps.Pool != nil {
		transactor = deps.Pool
	}
	events.RegisterRelayTask(
		workers, stdQueues.EventRelay, transactor, deps.Enqueuer, subscribers,
		events.WithRelayTimeout(deliverTimeout), events.WithRelayLogger(deps.Logger),
		events.WithRelayMeterProvider(deps.MeterProvider), events.WithRelayPeers(eventsCfg.Peers),
	)
	events.RegisterDeliverTask(
		workers, stdQueues.DomainEvents, transactor, subscribers,
		events.WithDeliverTimeout(deliverTimeout), events.WithDeliverLogger(deps.Logger),
		events.WithDeliverMeterProvider(deps.MeterProvider),
	)
	events.RegisterPeerDeliverTask(
		workers, stdQueues.DomainEvents, peerTransports,
		events.WithPeerDeliverTimeout(deliverTimeout), events.WithPeerDeliverLogger(deps.Logger),
		events.WithPeerDeliverMeterProvider(deps.MeterProvider),
	)
	events.RegisterRetentionCleanup(
		workers, transactor,
		events.WithRetentionQueue(app.QueueMaintenance), events.WithRetentionInboxSchema(eventsCfg.InboxSchema),
		events.WithRetentionClock(deps.Now),
	)
}

func buildEventPeerTransports(deps InfraDeps, eventsCfg events.Config) (map[string]events.EventTransport, error) {
	if len(eventsCfg.Peers) == 0 {
		return map[string]events.EventTransport{}, nil
	}
	var otelOpts []otelconnect.Option
	if deps.MeterProvider != nil {
		otelOpts = append(otelOpts, otelconnect.WithMeterProvider(deps.MeterProvider))
	}
	if deps.TracerProvider != nil {
		otelOpts = append(otelOpts, otelconnect.WithTracerProvider(deps.TracerProvider))
	}
	peerTransports, err := events.NewPeerTransports(
		eventsCfg.PeerName,
		eventsCfg.Peers,
		events.WithConnectOTelOptions(otelOpts...),
	)
	if err != nil {
		return nil, fmt.Errorf("bootstrap: build outbound event peer transports: %w", err)
	}
	return peerTransports, nil
}

func buildSiteModule(
	cfg APIConfig,
	iamMod *iam.Module,
	agentSession *agentsession.Module,
	localeMatcher *i18n.Matcher,
	container *app.Container,
	overlay Overlay,
	hasDB bool,
	mp metric.MeterProvider,
	publicReg *rpckit.ServiceRegistrar,
	catalogRules procedureRuleLookup,
) *site.Module {
	siteCfg := BuildSiteConfig(cfg)
	var needsInitialSetup func(context.Context) (bool, error)
	if iamMod != nil {
		siteCfg.AuthMethods = iamMod.CustomerAuthMethods()
		siteCfg.OAuthProviderDisplayNames = iamMod.CustomerOAuthProviderDisplayNames()
		siteCfg.PrimaryAuthMethod = iamMod.PrimaryAuthMethod()
		siteCfg.WebAuthnRPID = iamMod.WebAuthnRPID()
		if mode := toSiteTenancyMode(iamMod.TenancyMode()); mode.Valid() {
			siteCfg.TenancyMode = mode
		}
		siteCfg.RequireSignupConfirmation = iamMod.RequireSignupConfirmation()
		siteCfg.RequiredLegalDocuments = toSiteLegalDocuments(iamMod.RequiredLegalDocuments())
		if hasDB {
			needsInitialSetup = iamMod.NeedsInitialSetup
		}
	}
	siteCfg.DefaultLocale = localeMatcher.DefaultLocale()
	siteCfg.SupportedLocales = localeMatcher.SupportedLocales()
	if edition := strings.TrimSpace(overlay.SiteEdition); edition != "" {
		siteCfg.Edition = edition
	}
	defaultAdmission := site.AdmissionState{
		OpenSignup:              siteCfg.OpenSignup,
		WaitlistEnabled:         siteCfg.WaitlistEnabled,
		AllowTenantInviteSignup: siteCfg.AllowTenantInviteSignup,
	}
	var captchaProviders func(context.Context) []sitepub.CaptchaProvider
	if overlay.Captcha != nil {
		captchaProviders = overlay.Captcha.Providers
	}
	features := container.SiteFeatures()
	var mcpSvc mcppub.Service
	if hasDB && agentSession != nil {
		mcpSvc = agentSession.MCP()
	}
	return site.New(siteCfg, site.Dependencies{
		Features:          features,
		Admission:         buildSiteAdmissionResolver(iamMod, defaultAdmission),
		NeedsInitialSetup: needsInitialSetup,
		Captcha:           buildSiteCaptchaResolver(captchaProviders, publicReg),
		CliCatalog:        buildSiteCliCatalogResolver(catalogRules, features, mcpSvc),
		MeterProvider:     mp,
	})
}

func buildSiteCaptchaResolver(
	providersFn func(context.Context) []sitepub.CaptchaProvider,
	publicReg *rpckit.ServiceRegistrar,
) func(context.Context) *sitepub.CaptchaConfig {
	if providersFn == nil {
		return nil
	}
	return func(ctx context.Context) *sitepub.CaptchaConfig {
		providers := providersFn(ctx)
		if len(providers) == 0 {
			return nil
		}
		return &sitepub.CaptchaConfig{
			Providers:           slices.Clone(providers),
			ProtectedProcedures: collectProtectedCaptchaProcedures(publicReg),
		}
	}
}

func collectProtectedCaptchaProcedures(reg *rpckit.ServiceRegistrar) map[string]string {
	if reg == nil {
		return nil
	}
	procs := reg.Procedures()
	if len(procs) == 0 {
		return nil
	}
	var out map[string]string
	for _, proc := range procs {
		if !proc.Annotated || proc.CaptchaAction == "" {
			continue
		}
		if out == nil {
			out = make(map[string]string)
		}
		out[proc.Procedure] = proc.CaptchaAction
	}
	return out
}

func buildSiteAdmissionResolver(iamMod *iam.Module, fallback site.AdmissionState) func(context.Context) site.AdmissionState {
	return func(ctx context.Context) site.AdmissionState {
		if iamMod == nil {
			return fallback
		}
		policy := iamMod.ResolveAdmissionPolicy(ctx)
		return site.AdmissionState{
			OpenSignup:              policy.OpenSignup,
			WaitlistEnabled:         policy.WaitlistEnabled,
			AllowTenantInviteSignup: policy.AllowTenantInviteSignup,
		}
	}
}

func toSiteTenancyMode(mode iampub.TenancyMode) sitepub.TenancyMode {
	switch mode {
	case iampub.TenancyModeSingle:
		return sitepub.TenancyModeSingle
	case iampub.TenancyModeMulti:
		return sitepub.TenancyModeMulti
	default:
		return ""
	}
}

func toSiteLegalDocuments(docs []iampub.LegalDocument) []sitepub.LegalDocument {
	if len(docs) == 0 {
		return nil
	}
	out := make([]sitepub.LegalDocument, 0, len(docs))
	for _, doc := range docs {
		out = append(out, sitepub.LegalDocument{
			Type:    doc.Type,
			Version: doc.Version,
			URL:     doc.URL,
		})
	}
	return out
}

func resolveSiteErrorTracking(cfg APIConfig) *sitepub.ErrorTrackingConfig {
	effectiveTel, _ := telemetry.ApplyStandardOTelEnv(cfg.Telemetry)
	dsn := strings.TrimSpace(effectiveTel.ClientSentryDSN)
	if dsn == "" {
		return nil
	}
	env := strings.TrimSpace(effectiveTel.SentryEnvironment)
	if env == "" {
		env = strings.TrimSpace(effectiveTel.Environment)
	}
	if env == "" {
		env = strings.TrimSpace(cfg.Env)
	}
	return &sitepub.ErrorTrackingConfig{
		DSN:                     dsn,
		Environment:             env,
		Release:                 strings.TrimSpace(effectiveTel.SentryRelease),
		SampleRate:              effectiveTel.SentrySampleRate,
		ReplaySessionSampleRate: effectiveTel.ClientReplaySessionSampleRate,
		ReplayOnErrorSampleRate: effectiveTel.ClientReplayOnErrorSampleRate,
		Tunnel:                  strings.TrimSpace(effectiveTel.ClientSentryTunnel),
	}
}
