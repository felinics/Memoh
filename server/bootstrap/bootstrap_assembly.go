package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"slices"
	"strings"
	"uuid"

	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/otelconnect"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/trace"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/server/domains/iam"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/domains/notifications"
	"github.com/felinics/memoh/v2/server/domains/site"
	sitepub "github.com/felinics/memoh/v2/server/domains/site/public"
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
	security            SecurityConfig
	notifications       notifications.Config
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
	iam             *iam.Module
	workers         *jobs.Registry
}

type assemblyPlanes struct {
	publicRouter   *httpkit.Router
	internalRouter *httpkit.Router
	publicReg      *rpckit.ServiceRegistrar
	internalReg    *rpckit.ServiceRegistrar
}

type closerResource struct {
	closer io.Closer
}

func (r closerResource) Close() error {
	return r.closer.Close()
}

func newAssemblyPlanes(cfg APIConfig, deps InfraDeps) (assemblyPlanes, error) {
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

func buildAssembly(core coreAssembly, planes assemblyPlanes, siteMod *site.Module, deps InfraDeps) *Assembly {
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
		Site:              siteMod,
		IAM:               core.iam,
		Notifications:     core.notifications,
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
	publicReg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER, pubOTel, RequireValidExplicitBearer())
	publicReg.Use(rpckit.NewAuthInterceptor(publicReg))
	applyRegistrarMaxBodyBytes(publicReg, cfg.PublicHTTP.MaxBodyBytes)

	var internalReg *rpckit.ServiceRegistrar
	if cfg.InternalRPC.Enabled {
		internalOTel, intErr := rpckit.NewOTelInterceptor(true, internalOTelOptions(mp, tp)...)
		if intErr != nil {
			return nil, nil, fmt.Errorf("bootstrap: create internal OTel interceptor: %w", intErr)
		}
		internalReg = rpckit.NewRegistrar(commonv1.Plane_PLANE_INTERNAL, internalOTel, rpckit.NewInternalServerInterceptor(cfg.InternalRPC.SharedSecret))
		internalReg.Use(rpckit.NewAuthInterceptor(internalReg))
		applyRegistrarMaxBodyBytes(internalReg, cfg.InternalRPC.HTTP.MaxBodyBytes)
	}
	return publicReg, internalReg, nil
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
	ext Extension,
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
	mountExtraRoutes(ext, planes.publicReg, planes.publicRouter, planes.internalReg, planes.internalRouter)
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

func assembleCore(cfgs coreConfigs, deps InfraDeps, ext Extension) (coreAssembly, Extension, error) {
	if err := hardenCorePools(cfgs, deps); err != nil {
		return coreAssembly{}, Extension{}, err
	}
	cursorSealer, err := resolveOptionalCursorSealer(cfgs, deps)
	if err != nil {
		return coreAssembly{}, Extension{}, err
	}
	infra := resolveCoreInfra(deps)
	txPublisher, publisher := initCoreEventPublisher(deps)
	flagReg, ownsFlagReg, flagStore, flagEval := initCoreFlags(deps)
	breakerReg, ownsBreakerReg := initCoreBreakers(deps, flagEval)
	localeMatcher := BuildLocaleMatcher(cfgs.i18n)
	liveIAM := &liveIAMPort{}

	iamAvatarStorage, iamAvatarCloser, err := resolveIAMAvatarStorage(cfgs.iam, deps)
	if err != nil {
		return coreAssembly{}, Extension{}, err
	}
	notifMod := notifications.New(cfgs.notifications, notifications.Dependencies{
		Pool: deps.Pool, WorkerPool: deps.WorkerPool, LocaleMatcher: localeMatcher, CursorSealer: cursorSealer,
		MeterProvider: deps.MeterProvider, Logger: deps.Logger, Now: deps.Now,
		Users: liveIAM, Tenants: liveIAM, Extension: ext.Notifications,
	})
	resolvedExt := resolveCoreExtension(ext, CoreRuntime{
		Pool: deps.Pool, SystemReader: infra.systemReader, GlobalReader: infra.globalReader,
		WorkerPool: deps.WorkerPool, Events: publisher,
		Jobs: deps.Enqueuer, Flags: flagEval, FlagRegistry: flagReg, FlagStore: flagStore,
		BreakerRegistry: breakerReg, Redis: deps.Redis, Limiter: infra.limiter,
		LocaleMatcher: localeMatcher, CursorSealer: cursorSealer, IAM: liveIAM,
		IAMAvatarsEnabled: iamAvatarStorage != nil, IAMAvatarBaseURL: resolveIAMAvatarBaseURL(cfgs.iam, iamAvatarStorage), Notifications: notifMod,
		MeterProvider: deps.MeterProvider, TracerProvider: deps.TracerProvider, Logger: deps.Logger,
		Now: deps.Now, IsDev: IsDevEnv(cfgs.env),
	})
	iamMod := buildIAMModule(cfgs.iam, deps, infra, iamAvatarStorage, publisher, flagEval, localeMatcher, cursorSealer, notifMod, resolvedExt)
	liveIAM.mod = iamMod

	container, err := assembleCoreContainer(deps, flagReg, ownsFlagReg, breakerReg, ownsBreakerReg, iamAvatarCloser, notifMod, iamMod, resolvedExt)
	if err != nil {
		return coreAssembly{}, Extension{}, err
	}
	var (
		eventSubscribers *events.SubscriberRegistry
		workers          *jobs.Registry
	)
	if cfgs.includeWorkers {
		var wireErr error
		eventSubscribers, workers, wireErr = wireSubscribersAndWorkers(deps, container, resolvedExt)
		if wireErr != nil {
			_ = container.Close()
			return coreAssembly{}, Extension{}, wireErr
		}
	}
	topoSubs := bindPublisherTopology(txPublisher, cfgs.events, deps, container, resolvedExt, eventSubscribers)
	return coreAssembly{
		container: container, subscribers: eventSubscribers, topoSubscribers: topoSubs, publisher: publisher, flags: flagEval,
		flagStore: flagStore, flagRegistry: flagReg, breakerRegistry: breakerReg, localeMatcher: localeMatcher,
		cursorSealer: cursorSealer, notifications: notifMod, iam: iamMod, workers: workers,
	}, resolvedExt, nil
}

func bindPublisherTopology(
	txPub *events.TxPublisher,
	cfgEvents events.Config,
	deps InfraDeps,
	container *app.Container,
	resolvedExt Extension,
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
		if resolvedExt.RegisterEventSubscribers != nil {
			resolvedExt.RegisterEventSubscribers(topoSubs)
		}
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
	iamAvatarCloser io.Closer,
	notifMod *notifications.Module,
	iamMod *iam.Module,
	resolvedExt Extension,
) (*app.Container, error) {
	container := app.NewContainer(app.WithLogger(deps.Logger))
	if ownsBreakerReg {
		container.Add(breakerReg)
	}
	if iamAvatarCloser != nil {
		container.Add(closerResource{closer: iamAvatarCloser})
	}
	container.Add(notifMod, iamMod)
	container.Add(resolvedExt.Modules...)

	if err := registerAllFlags(flagReg, ownsFlagReg, container, resolvedExt); err != nil {
		_ = container.Close()
		return nil, err
	}
	if err := registerAllBreakers(breakerReg, ownsBreakerReg, container, resolvedExt); err != nil {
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

func resolveIAMAvatarStorage(cfg iam.Config, deps InfraDeps) (storage.Store, io.Closer, error) {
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
	store, closer, err := storage.OpenOptionalStore(cfg.AvatarStorage, opts...)
	if err != nil {
		return nil, nil, fmt.Errorf("bootstrap: init iam avatar storage: %w", err)
	}
	return store, closer, nil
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
	ext Extension,
) *iam.Module {
	roleContainer := app.NewContainer()
	if notifMod != nil {
		roleContainer.Add(notifMod)
	}
	roleContainer.Add(ext.Modules...)

	contributors := make([]iamspi.PermissionContributor, 0, len(ext.IAM.PermissionContributors)+1)
	contributors = append(contributors, iamspi.FromRolePermissionSet(roleContainer.RolePermissions()))
	contributors = append(contributors, ext.IAM.PermissionContributors...)

	iamExt := ext.IAM
	iamExt.PermissionContributors = contributors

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

func registerAllFlags(flagReg *flags.Registry, ownsFlagReg bool, container *app.Container, ext Extension) error {
	if ownsFlagReg {
		return registerFlagsInto(flagReg, container, ext)
	}
	// Shared caller-injected FlagRegistry (e.g., all-in-one API + Worker sharing one FlagStore):
	// stage definitions first to enforce intra-assembly uniqueness and validation, then merge missing keys
	// and propagate static config locks.
	staging := flags.NewRegistry()
	if err := registerFlagsInto(staging, container, ext); err != nil {
		return err
	}
	return mergeStagedFlags(flagReg, staging)
}

func registerFlagsInto(reg *flags.Registry, container *app.Container, ext Extension) error {
	if err := container.RegisterFlags(reg); err != nil {
		return fmt.Errorf("bootstrap: register module flags: %w", err)
	}
	if ext.RegisterFlags != nil {
		if err := ext.RegisterFlags(reg); err != nil {
			return fmt.Errorf("bootstrap: register extension flags: %w", err)
		}
	}
	return nil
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

func registerAllBreakers(breakerReg *circuitbreaker.Registry, ownsBreakerReg bool, container *app.Container, ext Extension) error {
	if ownsBreakerReg {
		if err := container.RegisterCircuitBreakers(breakerReg); err != nil {
			return fmt.Errorf("bootstrap: register module circuit breakers: %w", err)
		}
		if ext.RegisterCircuitBreakers != nil {
			if err := ext.RegisterCircuitBreakers(breakerReg); err != nil {
				return fmt.Errorf("bootstrap: register extension circuit breakers: %w", err)
			}
		}
		return nil
	}
	// Shared caller-injected BreakerRegistry (e.g., all-in-one API + Worker sharing one gauge registry):
	// stage definitions first to enforce intra-assembly uniqueness and validation, then merge missing keys.
	staging := circuitbreaker.NewRegistry(circuitbreaker.WithMeterProvider(metricnoop.NewMeterProvider()))
	if err := container.RegisterCircuitBreakers(staging); err != nil {
		return fmt.Errorf("bootstrap: register module circuit breakers: %w", err)
	}
	if ext.RegisterCircuitBreakers != nil {
		if err := ext.RegisterCircuitBreakers(staging); err != nil {
			return fmt.Errorf("bootstrap: register extension circuit breakers: %w", err)
		}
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
	ext Extension,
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
	if ext.RegisterEventSubscribers != nil {
		ext.RegisterEventSubscribers(eventSubscribers)
	}

	workers, err := newCoreWorkerRegistry(deps, eventsCfg, eventSubscribers)
	if err != nil {
		return nil, nil, err
	}
	container.RegisterWorkers(workers)
	if ext.ExtraWorkers != nil {
		ext.ExtraWorkers(workers)
	}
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
	localeMatcher *i18n.Matcher,
	container *app.Container,
	ext Extension,
	hasDB bool,
	mp metric.MeterProvider,
	publicReg *rpckit.ServiceRegistrar,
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
	if edition := strings.TrimSpace(ext.SiteEdition); edition != "" {
		siteCfg.Edition = edition
	}
	if ext.ConfigureSite != nil {
		ext.ConfigureSite(&siteCfg)
	}
	defaultAdmission := site.AdmissionState{
		OpenSignup:              siteCfg.OpenSignup,
		WaitlistEnabled:         siteCfg.WaitlistEnabled,
		AllowTenantInviteSignup: siteCfg.AllowTenantInviteSignup,
	}
	return site.New(siteCfg, site.Dependencies{
		Features:          container.SiteFeatures(),
		Admission:         buildSiteAdmissionResolver(iamMod, defaultAdmission),
		NeedsInitialSetup: needsInitialSetup,
		Captcha:           buildSiteCaptchaResolver(ext.CaptchaProviders, publicReg),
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

func mountExtraRoutes(
	ext Extension,
	publicReg *rpckit.ServiceRegistrar,
	publicRouter *httpkit.Router,
	internalReg *rpckit.ServiceRegistrar,
	internalRouter *httpkit.Router,
) {
	if ext.ExtraPublicMount != nil && publicReg != nil && publicRouter != nil {
		ext.ExtraPublicMount(publicReg, publicRouter)
	}
	if ext.ExtraInternalMount != nil && internalReg != nil && internalRouter != nil {
		ext.ExtraInternalMount(internalReg, internalRouter)
	}
}
