package agentsession

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	agentjobs "github.com/felinics/memoh/v2/server/domains/agentsession/internal/jobs"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/client"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/authority"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/eventbus"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/runner"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/schedule"
	operator "github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sessionoperator"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	mcpsvc "github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/mcp"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/media"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/provider"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/wire"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	mcppub "github.com/felinics/memoh/v2/server/domains/agentsession/public/mcp"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/domains/agentsession/spi"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/storage"
)

const (
	defaultModuleCloseTimeout   = 5 * time.Second
	completionRelayCapSnooze    = 100 * time.Millisecond
	dynamicRelayConflictSnooze  = 250 * time.Millisecond
	dynamicRelayOwnerWaitSnooze = 500 * time.Millisecond
)

var (
	_ app.PublicMounter             = (*Module)(nil)
	_ app.RolePermissionContributor = (*Module)(nil)
	_ app.DrainHook                 = (*Module)(nil)
	_ app.Closer                    = (*Module)(nil)
)

// Dependencies supplies the session and provider services. Zero values allow offline wiring.
type Dependencies struct {
	// Pool provides primary tenant-scoped FORCE RLS PostgreSQL access.
	Pool *db.Pool
	// AgentEventsPool optionally provides the dedicated PostgreSQL 18 pool for dynamic AgentSession events.
	// When nil, dynamic event operations fail closed.
	AgentEventsPool *db.Pool
	// ScanTimersAsOwner selects the verified single-DSN path for timer-only scans.
	ScanTimersAsOwner bool
	// AuthorizeSchedule checks tenant, owner and conversation access outside the
	// firing transaction. Nil disables discovery of user schedules.
	AuthorizeSchedule func(ctx context.Context, tenant, owner, conversation uuid.UUID) error
	// AcceptNewDynamicWaits optionally overrides admission of new dynamic waits when AgentEventsPool is set.
	// Nil inherits AgentEventsPool != nil; explicit false enters drain mode while keeping delivery, GC, and relay active.
	AcceptNewDynamicWaits *bool
	// EventPublisher optionally overrides the dynamic event publisher used by execution subscribers.
	EventPublisher eventbuspub.Publisher
	// Redis holds control intent and provisional output, not session history.
	Redis *redis.Client
	// Worker enables turn handoff only in a worker assembly.
	Worker bool
	// WorkspaceOperations connects the worker to the selected workspace.
	WorkspaceOperations public.WorkspaceOperations
	// WorkspaceConnectIssuer returns secret-free npm setup instructions during turns.
	WorkspaceConnectIssuer public.WorkspaceConnectIssuer
	// MediaStorage optionally provides tenant-isolated object storage for chat attachments and workspace media.
	MediaStorage storage.Store
	// ACPBridge connects provider probing and worker turns to external ACP subprocesses on workspaces.
	ACPBridge public.ACPBridge
	// ACPEnvDirectory lists workspaces visible to the caller for ACP client binding.
	ACPEnvDirectory public.ACPEnvironmentDirectory
	// CheckWorkspaceBinding checks tenant membership and registration on first input.
	CheckWorkspaceBinding func(context.Context, workspace.WorkspaceID) error
	// CheckMemberWorkspaceBinding checks active workspace access for an explicit tenant member
	// when a managed tool execution opens a child or independent conversation.
	CheckMemberWorkspaceBinding func(context.Context, uuid.UUID, uuid.UUID, workspace.WorkspaceID) error
	// Role selects the customer RPCs to mount on a non-worker host.
	Role app.Role
	// TenantTx optionally overrides Pool for tenant-scoped FORCE RLS transactions in unit tests.
	TenantTx db.TenantTransactor
	// Keyring optionally overrides the AEAD Keyring built from Config.
	Keyring *crypto.Keyring
	// CursorSealer seals and opens opaque AEAD keyset pagination cursors.
	CursorSealer *pagination.Sealer
	// HTTPClient optionally overrides outbound HTTP transports in tests.
	HTTPClient *http.Client
	// MeterProvider optionally overrides the OpenTelemetry MeterProvider for outbound HTTP instrumentation.
	MeterProvider metric.MeterProvider
	// TracerProvider optionally overrides the OpenTelemetry TracerProvider for outbound HTTP spans.
	TracerProvider trace.TracerProvider
	// Logger optionally overrides the structured logger used by the domain.
	Logger *slog.Logger
	// Now optionally overrides the UTC clock for deterministic tests.
	Now func() time.Time
	// Extension optionally supplies host SPI hooks such as UsageMeteringHook.
	Extension spi.Extension
	// WakeupConfig configures the isolated River instance, not the shared worker registry.
	WakeupConfig WakeupConfig
	// WakeupEnqueuer must be bound to the same isolated schema as the wakeup worker.
	WakeupEnqueuer kerneljobs.Enqueuer
}

// Module binds session turns and provider management to the same tenant store.
// It deliberately does not implement app.WorkerRegistrar: wakeups require a separate River schema.
type Module struct {
	pool                     *db.Pool
	tenantTx                 db.TenantTransactor
	clientSvc                *client.Service
	providerSvc              llm.Service
	mcpSvc                   *mcpsvc.Service
	operator                 sessionoperator.Service
	managedAsks              sessionoperator.ManagedAsks
	schedules                *schedule.Service
	authority                *authority.Resolver
	role                     app.Role
	drainObservers           context.CancelFunc
	drainTimedOut            atomic.Bool
	runner                   *runner.Runner
	executionTurns           *store.TurnStore
	systemDelivery           turncontrol.SystemDelivery
	wakeupDrain              *kerneljobs.DrainStop
	stopWakeupRunner         func(context.Context) error
	metrics                  *metrics.Recorder
	timeoutHandler           domain.AwaitTimeoutHandler
	completionRelayHandler   domain.CompletionRelayHandler
	dynamicEventRelayHandler domain.DynamicEventRelayHandler
	subagentRelayHandler     domain.SubagentNotificationRelayHandler
	eventBus                 *eventbus.AgentEventBus
	deliveryWorker           *eventbus.DeliveryWorker
	scheduleWorker           *schedule.Worker
	completionRelay          *eventbus.CompletionRelay
	dynamicEventRelay        *eventbus.DynamicEventRelay
	subagentRelay            *eventbus.SubagentNotificationRelay
	timeoutScanner           *runner.AwaitTimeoutScanner
	wakeupConfig             WakeupConfig
	logger                   *slog.Logger
	meterProvider            metric.MeterProvider
	tracerProvider           trace.TracerProvider
}

// Neither caller can recover the other capability by asserting the operator's type.
type (
	customerPort   struct{ sessionoperator.Service }
	managedAskPort struct {
		sessionoperator.ManagedAsks
		sessionoperator.ManagedCommands
		sessionoperator.ManagedMCPDirectory
	}
)

func newProviderServices(resolved Config, deps Dependencies, st *store.Store) (*client.Service, llm.Service, *mcpsvc.Service) {
	keyring := deps.Keyring
	if keyring == nil {
		kr, _, err := resolved.BuildKeyring()
		if err != nil {
			panic(fmt.Sprintf("llmrequests: build secret keyring: %v", err))
		}
		keyring = kr
	}

	wireExec := wire.NewExecutor(wire.Options{
		RequestTimeout:             resolved.RequestTimeout,
		ResponseHeaderTimeout:      resolved.ResponseHeaderTimeout,
		StreamIdleTimeout:          resolved.StreamIdleTimeout,
		AllowInsecureCustomBaseURL: resolved.AllowInsecureCustomBaseURL,
		MeterProvider:              deps.MeterProvider,
		TracerProvider:             deps.TracerProvider,
		HTTPClient:                 deps.HTTPClient,
	})
	clientSvc := client.New(client.Dependencies{
		TenantTx:                   deps.TenantTx,
		Store:                      st,
		Redis:                      deps.Redis,
		Keyring:                    keyring,
		Wire:                       wireExec,
		TargetResolver:             deps.Extension.TargetResolver,
		Metering:                   deps.Extension.Metering,
		AllowInsecureCustomBaseURL: resolved.AllowInsecureCustomBaseURL,
		ProbeTimeout:               resolved.RequestTimeout,
		Logger:                     deps.Logger,
	})
	providerSvc := provider.New(provider.Options{
		DefaultPageSize:            resolved.DefaultPageSize,
		MaxPageSize:                resolved.MaxPageSize,
		AllowInsecureCustomBaseURL: resolved.AllowInsecureCustomBaseURL,
	}, provider.Dependencies{
		TenantTx:        deps.TenantTx,
		Store:           st,
		Keyring:         keyring,
		CursorSealer:    deps.CursorSealer,
		Prober:          clientSvc,
		ACPBridge:       deps.ACPBridge,
		ACPEnvDirectory: acpDirectory(deps),

		CheckWorkspaceBinding:       deps.CheckWorkspaceBinding,
		CheckMemberWorkspaceBinding: deps.CheckMemberWorkspaceBinding,

		FetchUpstreamCatalog: upstreamCatalogFetcher(keyring, resolved.AllowInsecureCustomBaseURL, wireExec),
		FetchModelReference: func(ctx context.Context, wanted map[string]struct{}, source string) (domain.ReferenceResult, error) {
			ref, err := wireExec.FetchModelReference(ctx, wanted, source)
			return ref, client.MapWireError(err)
		},
		OnProviderChanged: clientSvc.InvalidateProvider,
		Logger:            deps.Logger,
		Now:               deps.Now,
	})
	return clientSvc, providerSvc, newMCPService(deps, st, keyring)
}

func upstreamCatalogFetcher(
	keyring *crypto.Keyring,
	allowInsecure bool,
	wireExec *wire.Executor,
) func(context.Context, store.ProviderRecord) (domain.UpstreamCatalog, error) {
	return func(ctx context.Context, rec store.ProviderRecord) (domain.UpstreamCatalog, error) {
		target, err := resolveDiscoveryTarget(rec, keyring, allowInsecure)
		if err != nil {
			return domain.UpstreamCatalog{}, err
		}
		upstream, err := wireExec.FetchUpstreamCatalog(ctx, target)
		return upstream, client.MapWireError(err)
	}
}

func resolveDiscoveryTarget(
	rec store.ProviderRecord,
	keyring *crypto.Keyring,
	allowInsecure bool,
) (domain.ResolvedTarget, error) {
	if !rec.Enabled {
		return domain.ResolvedTarget{}, apperr.New(apperr.KindPrecondition, llm.CodeProviderDisabled, "LLM provider is disabled")
	}
	catalog, err := domain.DecodeProviderCatalogLayers(
		rec.Protocol,
		rec.ConfigJSON,
		rec.ModelsJSON,
		rec.ModelReferenceJSON,
		rec.ExtraModelIDsJSON,
		rec.ModelOverridesJSON,
	)
	if err != nil {
		return domain.ResolvedTarget{}, err
	}
	cfg, err := domain.NormalizeAndValidateProtocolConfig(catalog.Config, allowInsecure)
	if err != nil {
		return domain.ResolvedTarget{}, err
	}
	ep, err := domain.ResolveEndpoint(cfg)
	if err != nil {
		return domain.ResolvedTarget{}, err
	}
	cred, err := resolveDiscoveryCredential(rec, keyring)
	if err != nil {
		return domain.ResolvedTarget{}, err
	}
	_, hasKey := cred.APIKey()
	if err := ep.ValidateHTTPAggregate(nil, cred.Mode(), hasKey, true); err != nil {
		return domain.ResolvedTarget{}, err
	}
	return domain.ResolvedTarget{
		ProviderID:     rec.ID,
		Endpoint:       ep,
		EndpointDigest: ep.EndpointDigest(),
		Capabilities:   llm.CapabilitiesFor(cfg),
		Credential:     cred,
	}, nil
}

func resolveDiscoveryCredential(rec store.ProviderRecord, keyring *crypto.Keyring) (spi.ResolvedCredential, error) {
	switch rec.AuthMode {
	case llm.AuthModeNone:
		return spi.NoCredential(), nil
	case llm.AuthModeAPIKey:
		return domain.DecryptProviderSecret(keyring, rec.TenantID, rec.ID, rec.SecretCiphertext)
	case llm.AuthModeOAuth:
		return spi.ResolvedCredential{}, apperr.New(apperr.KindPrecondition, llm.CodeAuthUnsupported, "OAuth provider authentication is not yet supported")
	default:
		return spi.ResolvedCredential{}, apperr.New(apperr.KindInternal, llm.CodeProviderStoreFailed, "unknown stored provider auth_mode")
	}
}

func acpDirectory(deps Dependencies) public.ACPEnvironmentDirectory {
	if deps.ACPEnvDirectory != nil {
		return deps.ACPEnvDirectory
	}
	dir, _ := deps.ACPBridge.(public.ACPEnvironmentDirectory)
	return dir
}

func newMCPService(deps Dependencies, st *store.Store, keyring *crypto.Keyring) *mcpsvc.Service {
	// Unlike administrator-configured models, personal servers are untrusted
	// even when a deployment allows private model proxies.
	return mcpsvc.New(mcpsvc.Options{}, mcpsvc.Dependencies{
		TenantTx:       deps.TenantTx,
		Store:          st,
		Keyring:        keyring,
		ACPBridge:      deps.ACPBridge,
		MeterProvider:  deps.MeterProvider,
		TracerProvider: deps.TracerProvider,
		Logger:         deps.Logger,
		Now:            deps.Now,
	})
}

func wakeupProducer(queue kerneljobs.Enqueuer, attempts int, turns *store.TurnStore) *agentjobs.WakeupEnqueuer {
	return agentjobs.NewWakeupEnqueuer(queue, attempts).WithNudger(func(ctx context.Context, req domain.WakeupRequest) {
		_ = turns.PushWakeupNudge(ctx, store.TurnKey{TenantID: req.TenantID, SessionID: req.SessionID})
	})
}

func configureTurns(m *Module, deps Dependencies) (*store.TurnStore, domain.WakeupHandler) {
	if !deps.Redis.Enabled() || (deps.Role != app.RoleClientConnector && deps.WakeupEnqueuer == nil) {
		return nil, nil
	}
	turns := store.NewTurnStore(deps.Redis)
	// The connector's customer operator can observe turns but never submit them.
	if turns == nil || deps.Role == app.RoleClientConnector {
		return turns, nil
	}
	wakeups := wakeupProducer(deps.WakeupEnqueuer, m.wakeupConfig.WakeupMaxAttempts, turns)
	if deps.Worker {
		wakeups.WithoutBatching()
	}
	return turns, wakeups.Dispatch
}

func configureOperators(m *Module, deps Dependencies, st *store.Store, turns *store.TurnStore, enqueue domain.WakeupHandler) {
	mediaStore := media.NewStore(deps.MediaStorage)
	var customerEvents *eventbus.AgentEventBus
	if deps.AgentEventsPool != nil {
		customerEvents = eventbus.New(deps.AgentEventsPool, store.NewEventStore(), nil, eventbus.Config{
			Logger: deps.Logger, Now: deps.Now, AcceptNewDynamicWaits: deps.AcceptNewDynamicWaits,
		})
	}
	op := operator.New(deps.TenantTx, st, turns, enqueue, deps.Logger).
		WithEventAwait(customerEvents, defaultAwaitAuthorizer(deps.TenantTx, st), deps.Now).
		WithCursorSealer(deps.CursorSealer).
		WithWorkspaceBindingCheck(deps.CheckWorkspaceBinding).
		WithMemberWorkspaceBindingCheck(deps.CheckMemberWorkspaceBinding).
		WithMediaStore(mediaStore)
	m.drainObservers = op.BindObservationDrain()
	m.operator = customerPort{op}
	if deps.Role == app.RoleBusinessAPI {
		return
	}
	m.authority = authority.New(deps.TenantTx, st, turns)
	if deps.TenantTx == nil || turns == nil || deps.WakeupEnqueuer == nil {
		return
	}
	// Managed calls must retain their own deadline, not a shared batch's.
	wake := wakeupProducer(deps.WakeupEnqueuer, m.wakeupConfig.WakeupMaxAttempts, turns).WithoutBatching()
	var (
		managedEvents   *eventbus.AgentEventBus
		completionStore *store.Store
	)
	if deps.AgentEventsPool != nil {
		managedDelivery := turncontrol.NewSystemDeliverer(turns, wake.Dispatch)
		managedEvents = eventbus.New(deps.AgentEventsPool, store.NewEventStore(), managedDelivery, eventbus.Config{
			Logger:                deps.Logger,
			MeterProvider:         deps.MeterProvider,
			Now:                   deps.Now,
			AcceptNewDynamicWaits: deps.AcceptNewDynamicWaits,
		})
		completionRelayEnq := agentjobs.NewCompletionRelayEnqueuer(deps.WakeupEnqueuer)
		completionStore = configureCompletionStore(st, true, completionRelayEnq)
	}
	managed := operator.New(deps.TenantTx, st, turns, wake.Dispatch, deps.Logger).
		WithCursorSealer(deps.CursorSealer).
		WithWorkspaceBindingCheck(deps.CheckWorkspaceBinding).
		WithMemberWorkspaceBindingCheck(deps.CheckMemberWorkspaceBinding).
		WithMediaStore(mediaStore).
		WithManagedProviders(m.providerSvc).
		WithManagedMCP(m.mcpSvc).
		WithEventAwait(managedEvents, defaultAwaitAuthorizer(deps.TenantTx, st), deps.Now).
		WithCompletionReadStore(completionStore)
	m.managedAsks = managedAskPort{ManagedAsks: managed, ManagedCommands: managed, ManagedMCPDirectory: managed}
	drainCustomer, drainManaged := m.drainObservers, managed.BindObservationDrain()
	m.drainObservers = func() {
		drainCustomer()
		drainManaged()
	}
}

// New constructs the session module. Validate custom wakeup settings before use.
// Invalid host roles and dedicated hosts configured as workers return nil.
func New(cfg Config, deps Dependencies) *Module {
	if !deps.Role.Valid() || (deps.Worker && deps.Role != app.RoleCombined) {
		return nil
	}
	if deps.TenantTx == nil && deps.Pool != nil {
		deps.TenantTx = deps.Pool
	}
	st := store.New()
	clientSvc, providerSvc, mcpService := newProviderServices(cfg.Resolve(), deps, st)
	wakeupConfig := normalizeWakeupConfig(deps.WakeupConfig)
	if deps.WakeupConfig.WakeupMaxAttempts <= 0 && cfg.WakeupMaxAttempts > 0 {
		wakeupConfig.WakeupMaxAttempts = cfg.WakeupMaxAttempts
	}
	m := &Module{
		pool:           deps.Pool,
		tenantTx:       deps.TenantTx,
		clientSvc:      clientSvc,
		providerSvc:    providerSvc,
		mcpSvc:         mcpService,
		role:           deps.Role,
		wakeupConfig:   wakeupConfig,
		logger:         deps.Logger,
		meterProvider:  deps.MeterProvider,
		tracerProvider: deps.TracerProvider,
	}
	turns, enqueue := configureTurns(m, deps)
	var (
		wakeups            *agentjobs.WakeupEnqueuer
		timeoutEnq         *agentjobs.AwaitTimeoutEnqueuer
		completionRelayEnq *agentjobs.CompletionRelayEnqueuer
		dynamicRelayEnq    *agentjobs.DynamicEventRelayEnqueuer
		systemDelivery     turncontrol.SystemDelivery
	)
	if turns != nil && deps.Role != app.RoleClientConnector && deps.WakeupEnqueuer != nil {
		wakeups = wakeupProducer(deps.WakeupEnqueuer, wakeupConfig.WakeupMaxAttempts, turns)
		if deps.Worker {
			wakeups.WithoutBatching()
		}
		timeoutEnq = agentjobs.NewAwaitTimeoutEnqueuer(deps.WakeupEnqueuer)
		completionRelayEnq = agentjobs.NewCompletionRelayEnqueuer(deps.WakeupEnqueuer)
		dynamicRelayEnq = agentjobs.NewDynamicEventRelayEnqueuer(deps.WakeupEnqueuer)
		subagentRelayEnq := agentjobs.NewSubagentNotificationRelayEnqueuer(deps.WakeupEnqueuer)
		systemDelivery = turncontrol.NewSystemDeliverer(turns, wakeups.Dispatch)
		m.systemDelivery = systemDelivery
		st = st.WithSubagentNotificationTrigger(func(ctx context.Context, tx db.WriteTx, tenantID uuid.UUID, parentSessionID public.SessionID, sourceEventID string) error {
			_, err := subagentRelayEnq.EnqueueTx(ctx, tx, domain.SubagentNotificationRelayRequest{
				TenantID:        tenantID,
				ParentSessionID: parentSessionID,
				SourceEventID:   sourceEventID,
			})
			return err
		})
	}
	if deps.Worker {
		m.initWorker(deps, st, clientSvc, turns, wakeups, timeoutEnq, completionRelayEnq, dynamicRelayEnq, systemDelivery, wakeupConfig)
	} else {
		configureOperators(m, deps, st, turns, enqueue)
		m.schedules = schedule.New(deps.TenantTx, st, deps.CursorSealer)
	}
	return m
}

// Client exposes direct inference and probes to callers with provider write permission.
func (m *Module) Client() llm.Client {
	if m == nil || m.clientSvc == nil {
		return nil
	}
	return m.clientSvc
}

// Providers exposes tenant-scoped management, read-only model selection and explicit probes.
func (m *Module) Providers() llm.Service {
	if m == nil {
		return nil
	}
	return m.providerSvc
}

// MCP exposes tenant- and user-scoped MCP server management and tool execution.
func (m *Module) MCP() mcppub.Service {
	if m == nil || m.mcpSvc == nil {
		return nil
	}
	return m.mcpSvc
}

// Operator exposes session admission and observation on the API server.
// Workers only consume admitted work and have no operator.
func (m *Module) Operator() sessionoperator.Service {
	if m == nil {
		return nil
	}
	return m.operator
}

// ManagedAsks exposes only the in-process ask operations on execution hosts.
// It returns nil without tenant storage, turn coordination or a wakeup producer.
func (m *Module) ManagedAsks() sessionoperator.ManagedAsks {
	if m == nil {
		return nil
	}
	return m.managedAsks
}

// EventPublisher exposes the narrow external dynamic event publisher on worker assemblies
// configured with a dedicated events database. Returns nil on API assemblies or when dynamic
// events are disabled.
func (m *Module) EventPublisher() eventbuspub.Publisher {
	if m == nil || m.eventBus == nil {
		return nil
	}
	return m.eventBus.Publisher()
}

// DrainObservers ends live observations without stopping any turns.
func (m *Module) DrainObservers() {
	if m != nil && m.drainObservers != nil {
		m.drainObservers()
	}
}

// OnDrain releases open-ended session observations during graceful server shutdown.
func (m *Module) OnDrain() {
	m.DrainObservers()
}

// Close releases observers and metric callbacks even if turn shutdown timed out.
func (m *Module) Close() error {
	if m == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultModuleCloseTimeout)
	defer cancel()
	return m.CloseContext(ctx)
}

// CloseContext releases observers and metric callbacks, stopping active turns under ctx
// unless an earlier shutdown drain already timed out.
func (m *Module) CloseContext(ctx context.Context) error {
	if m == nil {
		return nil
	}
	m.DrainObservers()
	// Join the module-owned drain even if an earlier waiter timed out.
	if m.wakeupDrain != nil {
		return errors.Join(m.wakeupDrain.Wait(context.WithoutCancel(ctx)), m.metrics.Close())
	}
	if m.drainTimedOut.Load() {
		return m.metrics.Close()
	}
	if m.stopWakeupRunner != nil {
		return errors.Join(m.stopWakeupRunner(context.WithoutCancel(ctx)), m.metrics.Close())
	}
	return errors.Join(
		m.StopTurns(ctx),
		m.stopBackgroundLoops(ctx),
		m.drainCompletionIntentsFinal(ctx),
		m.metrics.Close(),
	)
}

// RegisterPublic mounts both customer surfaces unless the process has a dedicated role.
func (m *Module) RegisterPublic(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	m.RegisterBusiness(reg, router)
	m.RegisterStreams(reg, router)
}

// RegisterBusiness mounts unary provider, chat and conversation RPCs.
func (m *Module) RegisterBusiness(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	if m == nil || m.role == app.RoleClientConnector || m.providerSvc == nil {
		return
	}
	transport.NewHandler(m.providerSvc).RegisterPublic(reg, router)
	if m.operator != nil {
		transport.NewChatHandler(m.operator).RegisterBusiness(reg, router)
	}
	if m.schedules != nil {
		transport.NewScheduleHandler(m.schedules).RegisterPublic(reg, router)
	}
}

// RegisterStreams mounts session streams and the entire MCP service on the
// connector surface. Stdio servers need the workspace link held by this host.
func (m *Module) RegisterStreams(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	if m == nil || m.role == app.RoleBusinessAPI {
		return
	}
	if m.operator != nil {
		transport.NewChatHandler(m.operator).RegisterStreams(reg, router)
	}
	if m.mcpSvc != nil {
		transport.NewMCPHandler(m.mcpSvc).RegisterPublic(reg, router)
	}
}

// RolePermissions contributes tenant-scoped provider and chat permissions to IAM.
func (*Module) RolePermissions() app.RolePermissionSet {
	return app.RolePermissionSet{
		TenantRoles: map[string][]authctx.Permission{
			"OWNER":  {public.PermProvidersRead, public.PermProvidersWrite, public.PermChatUse},
			"ADMIN":  {public.PermProvidersRead, public.PermProvidersWrite, public.PermChatUse},
			"MEMBER": {public.PermProvidersRead, public.PermChatUse},
		},
	}
}

func (m *Module) initWorker(
	deps Dependencies,
	st *store.Store,
	clientSvc *client.Service,
	turns *store.TurnStore,
	wakeups *agentjobs.WakeupEnqueuer,
	timeoutEnq *agentjobs.AwaitTimeoutEnqueuer,
	completionRelayEnq *agentjobs.CompletionRelayEnqueuer,
	dynamicRelayEnq *agentjobs.DynamicEventRelayEnqueuer,
	systemDelivery turncontrol.SystemDelivery,
	wakeupConfig WakeupConfig,
) {
	if turns == nil || wakeups == nil || deps.TenantTx == nil {
		return
	}
	m.executionTurns = turns
	enqueue := wakeups.Dispatch
	workerStore := configureWorkerStore(st, deps.AgentEventsPool != nil, completionRelayEnq, dynamicRelayEnq)
	eventsStore := store.NewEventStore()
	var eventsTx eventbus.EventsTransactor
	if deps.AgentEventsPool != nil {
		eventsTx = deps.AgentEventsPool
	}
	m.eventBus = eventbus.New(eventsTx, eventsStore, systemDelivery, eventbus.Config{
		Logger:                deps.Logger,
		MeterProvider:         deps.MeterProvider,
		Now:                   deps.Now,
		AcceptNewDynamicWaits: deps.AcceptNewDynamicWaits,
	})
	m.metrics = metrics.New(deps.MeterProvider, deps.Logger)
	opts := []runner.Option{
		runner.WithMetrics(m.metrics),
		runner.WithWorkspaceOperations(deps.WorkspaceOperations),
		runner.WithWorkspaceConnectIssuer(deps.WorkspaceConnectIssuer),
		runner.WithMediaStore(media.NewStore(deps.MediaStorage)),
		runner.WithACPBridge(deps.ACPBridge),
		runner.WithMCPSummaryLoader(m.mcpSvc.ListPromptSummaries),
		runner.WithHandoffTimeout(wakeupConfig.TurnHandoffTimeout),
		runner.WithAwaitSupport(m.eventBus, timeoutEnq, deps.Now),
		runner.WithExecutionWaitScheduler(func(ctx context.Context, tx db.WriteTx, tenantID uuid.UUID, sessionID public.SessionID, call domain.PendingToolCall) error {
			return agentjobs.ScheduleExecutionWaitTx(ctx, tx, deps.WakeupEnqueuer, tenantID, sessionID, call)
		}),
	}
	if deps.TenantTx != nil {
		opts = append(opts, runner.WithAwaitAuthorizer(defaultAwaitAuthorizer(deps.TenantTx, workerStore)))
	}
	m.runner = runner.New(
		deps.TenantTx, workerStore, client.WorkerModels(clientSvc), turns, enqueue, deps.Logger, wakeupConfig.MaxActiveTurns,
		opts...,
	)
	m.timeoutHandler = runner.NewAwaitTimeoutHandler(deps.TenantTx, workerStore, m.eventBus, systemDelivery, enqueue, deps.Now)
	m.initBackgroundWorkers(deps, workerStore, eventsStore, systemDelivery, timeoutEnq, wakeups)
}

func (m *Module) initBackgroundWorkers(
	deps Dependencies,
	workerStore *store.Store,
	eventsStore *store.EventStore,
	systemDelivery turncontrol.SystemDelivery,
	timeoutEnq *agentjobs.AwaitTimeoutEnqueuer,
	wakeups *agentjobs.WakeupEnqueuer,
) {
	timerReader := resolveTimerReader(deps)
	if deps.AuthorizeSchedule != nil && timerReader != nil {
		m.scheduleWorker = &schedule.Worker{
			Reader: timerReader, Pool: deps.TenantTx, Store: workerStore,
			Delivery: systemDelivery, Authorize: deps.AuthorizeSchedule, Logger: deps.Logger,
		}
	}
	if deps.AgentEventsPool != nil {
		m.deliveryWorker = eventbus.NewDeliveryWorker(
			deps.AgentEventsPool,
			eventsStore,
			systemDelivery,
			eventbus.NewPrimaryWaitChecker(deps.TenantTx, workerStore),
			eventbus.DeliveryWorkerConfig{
				Logger:        deps.Logger,
				MeterProvider: deps.MeterProvider,
				Now:           deps.Now,
			},
		)
		if deps.Pool != nil {
			m.completionRelay = eventbus.NewCompletionRelay(
				deps.Pool,
				workerStore,
				m.eventBus,
				eventbus.RelayConfig{
					Logger:        deps.Logger,
					MeterProvider: deps.MeterProvider,
					Now:           deps.Now,
				},
			)
		}
	}
	m.completionRelayHandler = func(ctx context.Context, req domain.CompletionRelayRequest) error {
		if m.completionRelay == nil {
			return eventbus.ErrDynamicEventsDisabled
		}
		report, err := m.completionRelay.RelaySession(ctx, req.TenantID, req.SessionID)
		if err != nil {
			return err
		}
		if report.HitCap {
			return kerneljobs.Snooze(completionRelayCapSnooze)
		}
		return nil
	}
	m.initDynamicEventRelay(deps, timerReader, workerStore, systemDelivery)
	m.initSubagentNotificationRelay(deps, timerReader, workerStore, systemDelivery, wakeups.Dispatch)
	if timerReader != nil && timeoutEnq != nil {
		m.timeoutScanner = runner.NewAwaitTimeoutScanner(
			timerReader, deps.TenantTx, workerStore, timeoutEnq, wakeups.EnqueueTx,
			runner.AwaitTimeoutScannerConfig{Logger: deps.Logger, Now: deps.Now},
		)
	}
}

func (m *Module) initDynamicEventRelay(
	deps Dependencies,
	timerReader db.SystemReadRunner,
	workerStore *store.Store,
	systemDelivery turncontrol.SystemDelivery,
) {
	if deps.TenantTx != nil {
		m.dynamicEventRelay = eventbus.NewDynamicEventRelay(
			timerReader,
			deps.TenantTx,
			workerStore,
			m.eventBus,
			systemDelivery,
			eventbus.DynamicRelayConfig{
				Logger: deps.Logger,
				Now:    deps.Now,
			},
		)
	}
	m.dynamicEventRelayHandler = func(ctx context.Context, req domain.DynamicEventRelayRequest) error {
		if m.dynamicEventRelay == nil {
			return eventbus.ErrDynamicRelayNotConfigured
		}
		err := m.dynamicEventRelay.RelayEvent(ctx, req.TenantID, req.EventID)
		switch {
		case errors.Is(err, eventbus.ErrOwnerWaitActive):
			return kerneljobs.Snooze(dynamicRelayOwnerWaitSnooze)
		case errors.Is(err, store.ErrTurnConflict):
			return kerneljobs.Snooze(dynamicRelayConflictSnooze)
		default:
			return err
		}
	}
}

func (m *Module) initSubagentNotificationRelay(
	deps Dependencies,
	timerReader db.SystemReadRunner,
	workerStore *store.Store,
	systemDelivery turncontrol.SystemDelivery,
	enqueue domain.WakeupHandler,
) {
	if deps.TenantTx != nil && systemDelivery != nil {
		var deliverOpening func(context.Context, store.SubagentStart) error
		if m.executionTurns != nil && enqueue != nil {
			turns := m.executionTurns
			deliverOpening = func(ctx context.Context, start store.SubagentStart) error {
				tc, reason, err := turncontrol.EncodeSubagentOpening(start)
				if err != nil {
					return err
				}
				key := store.TurnKey{TenantID: start.TenantID, SessionID: start.ChildSessionID}
				return turncontrol.DeliverOpeningControl(ctx, turns, enqueue, key, tc, reason)
			}
		}
		m.subagentRelay = eventbus.NewSubagentNotificationRelay(
			timerReader,
			deps.TenantTx,
			workerStore,
			systemDelivery,
			eventbus.SubagentRelayConfig{
				DeliverOpening: deliverOpening,
				Logger:         deps.Logger,
				Now:            deps.Now,
			},
		)
	}
	m.subagentRelayHandler = func(ctx context.Context, req domain.SubagentNotificationRelayRequest) error {
		if m.subagentRelay == nil {
			return eventbus.ErrSubagentRelayNotConfigured
		}
		err := m.subagentRelay.RelayNotification(ctx, req.TenantID, req.ParentSessionID, req.SourceEventID)
		if errors.Is(err, store.ErrTurnConflict) {
			return kerneljobs.Snooze(dynamicRelayConflictSnooze)
		}
		return err
	}
}

func resolveTimerReader(deps Dependencies) db.SystemReadRunner {
	if deps.Pool == nil {
		return nil
	}
	if deps.ScanTimersAsOwner && deps.AgentEventsPool == nil {
		return ownerAwaitReader{pool: deps.Pool}
	}
	return deps.Pool
}

func configureCompletionStore(
	st *store.Store,
	eventsEnabled bool,
	completionRelayEnq *agentjobs.CompletionRelayEnqueuer,
) *store.Store {
	if !eventsEnabled {
		return st
	}
	out := st.WithCompletionIntentsEnabled(true)
	if completionRelayEnq != nil {
		out = out.WithCompletionRelayTrigger(func(ctx context.Context, tx db.WriteTx, tenantID uuid.UUID, sessionID public.SessionID) error {
			_, err := completionRelayEnq.EnqueueTx(ctx, tx, domain.CompletionRelayRequest{
				TenantID:  tenantID,
				SessionID: sessionID,
			})
			return err
		})
	}
	return out
}

func configureWorkerStore(
	st *store.Store,
	eventsEnabled bool,
	completionRelayEnq *agentjobs.CompletionRelayEnqueuer,
	dynamicRelayEnq *agentjobs.DynamicEventRelayEnqueuer,
) *store.Store {
	workerStore := configureCompletionStore(st, eventsEnabled, completionRelayEnq)
	if dynamicRelayEnq != nil {
		workerStore = workerStore.WithDynamicEventRelayTrigger(func(ctx context.Context, tx db.WriteTx, tenantID uuid.UUID, eventID string) error {
			_, err := dynamicRelayEnq.EnqueueTx(ctx, tx, domain.DynamicEventRelayRequest{
				TenantID: tenantID,
				EventID:  eventID,
			})
			return err
		})
	}
	return workerStore
}
