package template

import (
	"log/slog"
	"time"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	domainjobs "github.com/felinics/memoh/v2/server/domains/_template/internal/jobs"
	"github.com/felinics/memoh/v2/server/domains/_template/internal/service"
	"github.com/felinics/memoh/v2/server/domains/_template/internal/store"
	"github.com/felinics/memoh/v2/server/domains/_template/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/_template/public"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

const (
	subItemCreated = "template.item_created"
	featureName    = "template"
)

var (
	_ app.PublicMounter             = (*Module)(nil)
	_ app.WorkerRegistrar           = (*Module)(nil)
	_ app.EventRegistrar            = (*Module)(nil)
	_ app.FeatureProvider           = (*Module)(nil)
	_ app.RolePermissionContributor = (*Module)(nil)
)

// Dependencies supplies explicit runtime infrastructure and telemetry providers for Module construction.
type Dependencies struct {
	// Pool provides the primary PostgreSQL pool for tenant-scoped FORCE RLS transactions.
	Pool *db.Pool
	// SystemReader provides least-privilege cross-tenant read access (role_system_ro) for background consumers.
	SystemReader db.SystemReadRunner
	// Events publishes transactional CloudEvents domain events inside tenant transactions.
	Events events.Publisher
	// Jobs enqueues durable background jobs via kernel/jobs inside tenant transactions.
	Jobs jobs.Enqueuer
	// Flags evaluates feature flags and kill-switches for progressive rollout.
	Flags flags.Evaluator
	// MeterProvider optionally overrides the OpenTelemetry MeterProvider used for domain metrics.
	MeterProvider metric.MeterProvider
	// TracerProvider optionally overrides the OpenTelemetry TracerProvider used for domain spans.
	TracerProvider trace.TracerProvider
	// Logger optionally overrides the structured logger used by the domain.
	Logger *slog.Logger
	// Now optionally overrides the UTC clock for deterministic tests.
	Now func() time.Time
}

// Module wires the template domain's concrete store, service, transport, event subscribers, and workers explicitly.
type Module struct {
	svc     *service.Service
	handler *transport.Handler
}

// New constructs the template domain Module with explicit compile-time dependencies.
// Passing zero-value Dependencies is safe for offline RPC procedure, worker, and subscriber contract tests.
func New(cfg Config, deps Dependencies) *Module {
	var tenantTx db.TenantTransactor
	if deps.Pool != nil {
		tenantTx = deps.Pool
	}
	svc := service.New(
		service.Options{MaxItemsPerTenant: cfg.MaxItemsPerTenant},
		service.Dependencies{
			TenantTx:       tenantTx,
			Store:          store.New(),
			Events:         deps.Events,
			Jobs:           deps.Jobs,
			Flags:          deps.Flags,
			MeterProvider:  deps.MeterProvider,
			TracerProvider: deps.TracerProvider,
			Logger:         deps.Logger,
			Now:            deps.Now,
		},
	)
	return &Module{
		svc:     svc,
		handler: transport.NewHandler(svc),
	}
}

// API returns the narrow synchronous capability contract exposed to peer domains.
func (m *Module) API() public.API {
	return m.svc
}

// RegisterPublic mounts customer-plane ConnectRPC services and optional edge routes onto reg and router.
func (m *Module) RegisterPublic(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	m.handler.RegisterPublic(reg, router)
}

// RegisterWorkers mounts domain queues and guarded background tasks onto reg.
func (m *Module) RegisterWorkers(reg *jobs.Registry) {
	domainjobs.Register(reg, m.svc)
}

// RegisterEventSubscribers mounts idempotent domain event subscribers onto reg.
// kernel/events deduplicates deliveries automatically via sys_event_inbox inside the same transaction.
func (m *Module) RegisterEventSubscribers(reg *events.SubscriberRegistry) {
	if reg == nil {
		return
	}
	reg.Register(events.Subscriber{
		Name:       subItemCreated,
		EventTypes: []string{public.EventItemCreatedV1},
		Handler:    events.TxHandler(m.svc.HandleItemCreatedTx),
	})
}

// SiteFeatures advertises client-discoverable capability identifiers provided by this module.
func (m *Module) SiteFeatures() []string {
	return []string{featureName}
}

// RolePermissions contributes template domain RBAC permissions into the IAM policy matrix.
func (m *Module) RolePermissions() app.RolePermissionSet {
	return app.RolePermissionSet{
		TenantRoles: map[string][]authctx.Permission{
			"OWNER":  public.DefaultOwnerPermissions(),
			"ADMIN":  public.DefaultOwnerPermissions(),
			"MEMBER": {public.PermRead},
		},
	}
}
