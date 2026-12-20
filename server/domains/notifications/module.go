package notifications

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"go.opentelemetry.io/otel/metric"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/metrics"
	notifevents "github.com/felinics/memoh/v2/server/domains/notifications/internal/service/events"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/service/inbox"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/store"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/templates"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/notifications/public"
	notifspi "github.com/felinics/memoh/v2/server/domains/notifications/spi"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/i18n"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

// PeriodicInboxPurgeID uniquely identifies the periodic maintenance cleanup purging aged personal inbox items.
const PeriodicInboxPurgeID = "notifications.inbox.purge_aged"

const (
	subUserErasure   = "notifications.inbox.user_erasure"
	subSecurityAlert = "notifications.inbox.security_alert"
	subTenantCleanup = "notifications.inbox.tenant_cleanup"
)

var (
	_ app.PublicMounter             = (*Module)(nil)
	_ app.EventRegistrar            = (*Module)(nil)
	_ app.WorkerRegistrar           = (*Module)(nil)
	_ app.FeatureProvider           = (*Module)(nil)
	_ app.RolePermissionContributor = (*Module)(nil)
)

// Dependencies supplies runtime database handles, cross-domain readers, telemetry, and SPI extensions
// for OSS personal inbox Module construction. Passing nil handles is safe for offline wiring tests.
type Dependencies struct {
	// Pool provides primary global/actor-scoped database access.
	Pool *db.Pool
	// WorkerPool optionally provides role_worker database access for periodic inbox retention cleanup
	// and background event subscribers. Falls back to Pool when nil (for single-pool self-hosted deployments).
	WorkerPool *db.Pool
	// LocaleMatcher resolves BCP-47 locales for personal inbox template rendering.
	LocaleMatcher *i18n.Matcher
	// MeterProvider optionally overrides the OpenTelemetry MeterProvider used for notifications counters.
	MeterProvider metric.MeterProvider
	// Logger optionally supplies a structured logger for personal inbox and event subscribers.
	Logger *slog.Logger
	// Now optionally overrides the UTC clock for deterministic tests.
	Now func() time.Time
	// Users resolves customer user locale by ID for zero-PII security alert inbox subscribers.
	Users iampub.DirectoryReader
	// Tenants verifies tenant membership for tenant-scoped preference reads and mutations (fail-closed).
	Tenants iampub.TenantReader
	// CursorSealer seals and authenticates opaque AEAD keyset pagination cursors.
	CursorSealer *pagination.Sealer
	// Extension plugs custom inbox template packs, programmatic templates, categories, and 4NF preference channels.
	Extension notifspi.Extension
}

// Module wires OSS personal inbox persistence, 4NF preference registries, plain-text templates,
// CloudEvents subscribers, periodic retention cleanup, and customer ConnectRPC transport.
type Module struct {
	cfg        Config
	now        func() time.Time
	categories *notifspi.CategoryRegistry
	channels   *notifspi.ChannelRegistry
	templates  *templates.Engine
	inbox      *inbox.Service
	events     *notifevents.Service
	handler    *transport.Handler
}

// New constructs the OSS personal inbox and 4NF preferences Module from cfg and Dependencies.
func New(cfg Config, deps Dependencies) *Module {
	cfg = normalizeModuleConfig(cfg)
	localeMatcher := deps.LocaleMatcher
	if localeMatcher == nil {
		localeMatcher = i18n.DefaultMatcher()
	}

	categories, channels, tmplEngine := buildRegistriesAndTemplates(cfg, deps, localeMatcher)
	globalTx, actorRead := splitPoolHandles(deps.Pool)
	workerPool := deps.WorkerPool
	if workerPool == nil {
		workerPool = deps.Pool
	}
	workerTx, _ := splitPoolHandles(workerPool)

	st := store.New()
	metricsRec := metrics.New(metrics.Options{
		MeterProvider: deps.MeterProvider,
		Logger:        deps.Logger,
	})

	inboxSvc := inbox.New(
		inbox.Options{DefaultPageSize: cfg.DefaultPageSize, MaxPageSize: cfg.MaxPageSize},
		inbox.Dependencies{
			GlobalTx: globalTx, ActorRead: actorRead, Store: st, Templates: tmplEngine,
			Categories: categories, Channels: channels, Metrics: metricsRec, LocaleMatcher: localeMatcher,
			Users: deps.Users, Tenants: deps.Tenants, CursorSealer: deps.CursorSealer,
			Logger: deps.Logger, Now: deps.Now,
		},
	)

	eventsSvc := notifevents.New(notifevents.Dependencies{
		GlobalTx:                workerTx,
		Store:                   st,
		Inbox:                   inboxSvc,
		Users:                   deps.Users,
		LocaleMatcher:           localeMatcher,
		Logger:                  deps.Logger,
		Now:                     deps.Now,
		InboxRetention:          cfg.InboxRetention,
		TenantCleanupBatchLimit: clampCleanupBatchLimit(cfg.CleanupBatchLimit),
	})

	return &Module{
		cfg:        cfg,
		now:        deps.Now,
		categories: categories,
		channels:   channels,
		templates:  tmplEngine,
		inbox:      inboxSvc,
		events:     eventsSvc,
		handler:    transport.NewHandler(inboxSvc, localeMatcher),
	}
}

func buildRegistriesAndTemplates(
	cfg Config,
	deps Dependencies,
	localeMatcher *i18n.Matcher,
) (*notifspi.CategoryRegistry, *notifspi.ChannelRegistry, *templates.Engine) {
	categories, err := domain.NewCategoryRegistry(deps.Extension.ExtraCategories...)
	if err != nil {
		panic(fmt.Sprintf("notifications: build category registry: %v", err))
	}
	channels, err := domain.NewChannelRegistry(deps.Extension.ExtraChannels...)
	if err != nil {
		panic(fmt.Sprintf("notifications: build channel registry: %v", err))
	}
	tmplEngine, err := templates.NewEngine(templates.Options{
		OverrideDir:       cfg.TemplatesOverrideDir,
		LocaleOverrideDir: cfg.LocaleOverrideDir,
		AppName:           cfg.AppName,
		Matcher:           localeMatcher,
		TemplatePacks:     deps.Extension.InboxTemplatePacks,
		ExtraTemplates:    deps.Extension.InboxTemplates,
	})
	if err != nil {
		panic(fmt.Sprintf("notifications: compile inbox templates: %v", err))
	}
	return categories, channels, tmplEngine
}

// InAppWriter returns the narrow personal inbox writer contract for peer consumers.
func (m *Module) InAppWriter() public.InAppWriter {
	return m.inbox
}

// RolePermissions contributes account-scoped personal inbox read/write permissions to customer sessions and PATs.
func (*Module) RolePermissions() app.RolePermissionSet {
	return app.RolePermissionSet{
		AccountPerms: []authctx.Permission{
			public.PermInboxRead,
			public.PermInboxWrite,
		},
	}
}

// PreferenceReader returns the narrow 4NF preference reader contract for peer consumers and extensions.
func (m *Module) PreferenceReader() public.PreferenceReader {
	return m.inbox
}

// ChannelPreferenceWriter returns the narrow 4NF single-channel preference writer contract for extensions.
func (m *Module) ChannelPreferenceWriter() public.ChannelPreferenceWriter {
	return m.inbox
}

// CategoryRegistry returns the open-set CategoryRegistry containing all built-in and extension categories.
func (m *Module) CategoryRegistry() *notifspi.CategoryRegistry {
	if m == nil {
		return nil
	}
	return m.categories
}

// ChannelRegistry returns the open-set ChannelRegistry containing all built-in and extension preference channels.
func (m *Module) ChannelRegistry() *notifspi.ChannelRegistry {
	if m == nil {
		return nil
	}
	return m.channels
}

// InboxTemplateRegistry returns the open-set InboxTemplateRegistry containing all built-in and extension inbox templates.
func (m *Module) InboxTemplateRegistry() *notifspi.InboxTemplateRegistry {
	if m == nil || m.templates == nil {
		return nil
	}
	return m.templates.Registry()
}

// RegisteredInboxTemplateIDs returns the sorted identifiers of all registered personal inbox templates.
func (m *Module) RegisteredInboxTemplateIDs() []string {
	reg := m.InboxTemplateRegistry()
	if reg == nil {
		return nil
	}
	specs := reg.List()
	ids := make([]string, len(specs))
	for i, spec := range specs {
		ids[i] = spec.ID
	}
	return ids
}

// Catalog returns the merged i18n message catalog backing the module's inbox template engine.
func (m *Module) Catalog() *i18n.Catalog {
	if m == nil || m.templates == nil {
		return nil
	}
	return m.templates.Catalog()
}

// RenderInboxPreview renders any registered personal inbox template for preview or testing.
func (m *Module) RenderInboxPreview(locale string, payload public.InboxTemplatePayload) (string, notifspi.RenderedInboxItem, error) {
	if m == nil || m.templates == nil {
		return "", notifspi.RenderedInboxItem{}, errors.New("notifications: inbox template engine is not initialized")
	}
	return m.templates.RenderInboxPreview(locale, payload)
}

// RegisterPublic mounts customer-plane memoh.notifications.v1.NotificationService onto reg and router.
func (m *Module) RegisterPublic(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	m.handler.RegisterPublic(reg, router)
}

// SiteFeatures returns the capability feature identifiers provided by the OSS notifications domain.
func (m *Module) SiteFeatures() []string {
	return []string{"notifications.in_app"}
}

// RegisterEventSubscribers registers OSS personal inbox CloudEvents consumers onto reg.
func (m *Module) RegisterEventSubscribers(reg *events.SubscriberRegistry) {
	if reg == nil {
		return
	}
	reg.Register(events.Subscriber{
		Name:       subUserErasure,
		EventTypes: []string{iampub.EventUserDeletedV1},
		Handler:    events.GlobalTxHandler(m.events.HandleUserDeletedTx),
	})
	reg.Register(events.Subscriber{
		Name:       subSecurityAlert,
		EventTypes: []string{iampub.EventSecurityAlertV1},
		Handler:    events.EffectHandler(m.events.HandleSecurityAlert),
	})
	reg.Register(events.Subscriber{
		Name:       subTenantCleanup,
		EventTypes: []string{iampub.EventTenantDeletedV1},
		Handler:    events.EffectHandler(m.events.HandleTenantDeleted),
	})
}

// RegisterWorkers registers bounded periodic TTL cleanup for aged personal inbox items on the maintenance queue.
func (m *Module) RegisterWorkers(reg *kerneljobs.Registry) {
	if reg == nil || m == nil || m.events == nil {
		return
	}
	app.RegisterStandardQueues(reg)
	kerneljobs.RegisterPeriodicCleanup(reg, m.inboxCleanupSpec())
}

func (m *Module) inboxCleanupSpec() kerneljobs.CleanupSpec {
	return kerneljobs.CleanupSpec{
		ID:          PeriodicInboxPurgeID,
		Queue:       app.QueueMaintenance,
		Interval:    m.cfg.CleanupInterval,
		Timeout:     m.cfg.CleanupTimeout,
		BatchLimit:  m.cfg.CleanupBatchLimit,
		MaxBatches:  m.cfg.CleanupMaxBatches,
		Now:         m.now,
		DeleteBatch: m.events.PurgeAgedInboxBatch,
	}
}

func normalizeModuleConfig(cfg Config) Config {
	if cfg.DefaultPageSize <= 0 {
		cfg.DefaultPageSize = pagination.DefaultPageSize
	}
	if cfg.MaxPageSize <= 0 {
		cfg.MaxPageSize = pagination.MaxPageSize
	}
	if strings.TrimSpace(cfg.AppName) == "" {
		cfg.AppName = defaultAppName
	}
	if cfg.InboxRetention <= 0 {
		cfg.InboxRetention = defaultInboxRetention
	}
	if cfg.CleanupInterval <= 0 {
		cfg.CleanupInterval = defaultCleanupInterval
	}
	if cfg.CleanupTimeout <= 0 {
		cfg.CleanupTimeout = defaultCleanupTimeout
	}
	if cfg.CleanupBatchLimit <= 0 {
		cfg.CleanupBatchLimit = defaultCleanupBatchLimit
	}
	if cfg.CleanupMaxBatches <= 0 {
		cfg.CleanupMaxBatches = defaultCleanupMaxBatches
	}
	return cfg
}

func clampCleanupBatchLimit(v int) int32 {
	if v <= 0 {
		return defaultCleanupBatchLimit
	}
	if v > math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(v)
}

func splitPoolHandles(pool *db.Pool) (db.GlobalTransactor, db.ActorReadRunner) {
	if pool == nil {
		return nil, nil
	}
	return pool, pool
}
