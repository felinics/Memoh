package agentsession

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	agentjobs "github.com/felinics/memoh/v2/server/domains/agentsession/internal/jobs"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/client"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/runner"
	operator "github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sessionoperator"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/provider"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/wire"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/domains/agentsession/spi"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

const defaultModuleCloseTimeout = 5 * time.Second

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
	// Redis holds control intent and provisional output, not session history.
	Redis *redis.Client
	// Worker enables turn handoff only in a worker assembly.
	Worker bool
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
	pool           *db.Pool
	clientSvc      *client.Service
	providerSvc    llm.Service
	operator       sessionoperator.Service
	drainObservers context.CancelFunc
	drainTimedOut  atomic.Bool
	runner         *runner.Runner
	metrics        *metrics.Recorder
	wakeupConfig   WakeupConfig
	logger         *slog.Logger
	meterProvider  metric.MeterProvider
	tracerProvider trace.TracerProvider
}

func newProviderServices(resolved Config, deps Dependencies, st *store.Store) (*client.Service, llm.Service) {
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
	return clientSvc, provider.New(provider.Options{
		DefaultPageSize:            resolved.DefaultPageSize,
		MaxPageSize:                resolved.MaxPageSize,
		AllowInsecureCustomBaseURL: resolved.AllowInsecureCustomBaseURL,
	}, provider.Dependencies{
		TenantTx:     deps.TenantTx,
		Store:        st,
		Keyring:      keyring,
		CursorSealer: deps.CursorSealer,
		Prober:       clientSvc,
		FetchModels:  client.CatalogFetcher(clientSvc, wireExec.FetchModelCatalog),
		FillWindows: func(ctx context.Context, source string, catalog []llm.ModelSpec) (int32, error) {
			filled, err := wireExec.FillContextWindows(ctx, source, catalog)
			return filled, client.MapWireError(err)
		},
		OnProviderChanged: clientSvc.InvalidateProvider,
		Logger:            deps.Logger,
		Now:               deps.Now,
	})
}

// New constructs the session module. Validate custom wakeup settings before use.
func New(cfg Config, deps Dependencies) *Module {
	if deps.TenantTx == nil && deps.Pool != nil {
		deps.TenantTx = deps.Pool
	}
	st := store.New()
	clientSvc, providerSvc := newProviderServices(cfg.Resolve(), deps, st)
	wakeupConfig := normalizeWakeupConfig(deps.WakeupConfig)
	if deps.WakeupConfig.WakeupMaxAttempts <= 0 && cfg.WakeupMaxAttempts > 0 {
		wakeupConfig.WakeupMaxAttempts = cfg.WakeupMaxAttempts
	}
	m := &Module{
		pool:           deps.Pool,
		clientSvc:      clientSvc,
		providerSvc:    providerSvc,
		wakeupConfig:   wakeupConfig,
		logger:         deps.Logger,
		meterProvider:  deps.MeterProvider,
		tracerProvider: deps.TracerProvider,
	}
	var turns *store.TurnStore
	var enqueue domain.WakeupHandler
	if deps.Redis.Enabled() && deps.WakeupEnqueuer != nil {
		turns = store.NewTurnStore(deps.Redis)
		wakeups := agentjobs.NewWakeupEnqueuer(deps.WakeupEnqueuer, wakeupConfig.WakeupMaxAttempts).WithNudger(func(ctx context.Context, req domain.WakeupRequest) {
			_ = turns.PushWakeupNudge(ctx, store.TurnKey{TenantID: req.TenantID, SessionID: req.SessionID})
		})
		if deps.Worker {
			wakeups.WithoutBatching()
		}
		enqueue = wakeups.Dispatch
	}
	if deps.Worker {
		if turns != nil && enqueue != nil && deps.TenantTx != nil {
			rec := metrics.New(deps.MeterProvider, deps.Logger)
			m.metrics = rec
			m.runner = runner.New(
				deps.TenantTx,
				st,
				client.WorkerModels(clientSvc),
				turns,
				enqueue,
				deps.Logger,
				wakeupConfig.MaxActiveTurns,
				runner.WithMetrics(rec),
				runner.WithHandoffTimeout(wakeupConfig.TurnHandoffTimeout),
			)
		}
	} else {
		op := operator.New(deps.TenantTx, st, turns, enqueue, deps.Logger).WithCursorSealer(deps.CursorSealer)
		m.drainObservers = op.BindObservationDrain()
		m.operator = op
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

// Operator exposes session admission and observation on the API server.
// Workers only consume admitted work and have no operator.
func (m *Module) Operator() sessionoperator.Service {
	if m == nil {
		return nil
	}
	return m.operator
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
	m.DrainObservers()
	var stopErr error
	if !m.drainTimedOut.Load() {
		ctx, cancel := context.WithTimeout(context.Background(), defaultModuleCloseTimeout)
		defer cancel()
		stopErr = m.StopTurns(ctx)
	}
	return errors.Join(stopErr, m.metrics.Close())
}

// RegisterPublic mounts the same provider and session services available to Go callers.
func (m *Module) RegisterPublic(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	if m == nil || m.providerSvc == nil {
		return
	}
	transport.NewHandler(m.providerSvc).RegisterPublic(reg, router)
	if m.operator != nil {
		transport.NewChatHandler(m.operator).RegisterPublic(reg, router)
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
