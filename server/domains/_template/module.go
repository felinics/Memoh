package template

import (
	"log/slog"
	"time"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	domainjobs "github.com/felinics/memoh/v2/server/domains/_template/internal/jobs"
	"github.com/felinics/memoh/v2/server/domains/_template/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/_template/internal/service/item"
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
	// TenantTx optionally overrides Pool for tenant-scoped FORCE RLS transactions in unit tests.
	TenantTx db.TenantTransactor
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

// Module wires the template domain's store, metrics, service subpackages, transport, event subscribers, and workers explicitly.
type Module struct {
	itemSvc *item.Service
	handler *transport.Handler
}

// New constructs the template domain Module with explicit compile-time dependencies.
// Passing zero-value Dependencies is safe for offline RPC procedure, worker, and subscriber contract tests.
func New(cfg Config, deps Dependencies) *Module {
	tenantTx := deps.TenantTx
	if tenantTx == nil && deps.Pool != nil {
		tenantTx = deps.Pool
	}
	st := store.New()
	rec := metrics.New(metrics.Options{
		MeterProvider: deps.MeterProvider,
		Logger:        deps.Logger,
	})
	itemSvc := item.New(
		item.Options{MaxItemsPerTenant: cfg.MaxItemsPerTenant},
		item.Dependencies{
			TenantTx:       tenantTx,
			Repo:           st,
			Events:         deps.Events,
			Jobs:           deps.Jobs,
			Flags:          deps.Flags,
			Metrics:        rec,
			TracerProvider: deps.TracerProvider,
			Logger:         deps.Logger,
			Now:            deps.Now,
		},
	)
	return &Module{
		itemSvc: itemSvc,
		handler: transport.NewHandler(itemSvc),
	}
}

// API returns the narrow synchronous capability contract exposed to peer domains.
func (m *Module) API() public.API {
	return m.itemSvc
}

// RegisterPublic mounts customer-plane ConnectRPC services and optional edge routes onto reg and router.
func (m *Module) RegisterPublic(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	m.handler.RegisterPublic(reg, router)
}

// RegisterWorkers mounts domain queues and guarded background tasks onto reg.
func (m *Module) RegisterWorkers(reg *jobs.Registry) {
	domainjobs.Register(reg, m.itemSvc)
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
		Handler:    events.TxHandler(m.itemSvc.HandleItemCreatedTx),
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
