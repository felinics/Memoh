// Package service coordinates tenant-scoped template use cases and their transactional side effects.
package service

import (
	"context"
	"encoding/json/v2"
	"log/slog"
	"time"
	"uuid"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/domains/_template/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/_template/internal/store"
	"github.com/felinics/memoh/v2/server/domains/_template/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

// FlagEnableTemplateWrites gates write operations for progressive rollout or emergency kill-switch.
const FlagEnableTemplateWrites = "template.writes_enabled"

const (
	defaultMaxItemsPerTenant = 100
	telemetryScope           = "memoh.template"
	metricItemsCreated       = "template.items.created"
)

var _ public.API = (*Service)(nil)

// Options configures service limits without duplicating root Config structs.
type Options struct {
	MaxItemsPerTenant int
}

// Dependencies bundles concrete store, runtime handles, and telemetry providers for Service.
type Dependencies struct {
	TenantTx       db.TenantTransactor
	Store          *store.Store
	Events         events.Publisher
	Jobs           jobs.Enqueuer
	Flags          flags.Evaluator
	MeterProvider  metric.MeterProvider
	TracerProvider trace.TracerProvider
	Logger         *slog.Logger
	Now            func() time.Time
}

// Service coordinates transactions, domain invariants, outbox events, background jobs, and pagination.
type Service struct {
	opts         Options
	tx           db.TenantTransactor
	store        *store.Store
	events       events.Publisher
	jobs         jobs.Enqueuer
	flags        flags.Evaluator
	itemsCreated metric.Int64Counter
	logger       *slog.Logger
	tracer       trace.Tracer
	now          func() time.Time
}

// New constructs a template Service wired directly to concrete *store.Store and OTel telemetry providers.
func New(opts Options, deps Dependencies) *Service {
	if opts.MaxItemsPerTenant <= 0 {
		opts.MaxItemsPerTenant = defaultMaxItemsPerTenant
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	tracerProvider := deps.TracerProvider
	if tracerProvider == nil {
		tracerProvider = otel.GetTracerProvider()
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &Service{
		opts:         opts,
		tx:           deps.TenantTx,
		store:        deps.Store,
		events:       deps.Events,
		jobs:         deps.Jobs,
		flags:        deps.Flags,
		itemsCreated: newItemsCreatedCounter(deps.MeterProvider, logger),
		logger:       logger,
		tracer:       tracerProvider.Tracer(telemetryScope),
		now:          nowFn,
	}
}

// CreateItem validates invariants, checks feature flags, persists the item inside WithinTenantTx,
// and atomically publishes a CloudEvent plus a background job.
func (s *Service) CreateItem(ctx context.Context, in public.CreateItemInput) (public.Item, error) {
	ctx, span := s.tracer.Start(ctx, "template.CreateItem")
	defer span.End()

	candidate, err := domain.NewItem(in.TenantID, in.ActorID, in.Name, s.now())
	if err != nil {
		return public.Item{}, err
	}
	if s.flags != nil && !s.flags.IsReleaseEnabled(ctx, FlagEnableTemplateWrites, in.TenantID, true) {
		return public.Item{}, apperr.New(apperr.KindPermissionDenied, public.CodeFeatureBlocked, "template item creation is currently disabled")
	}
	if s.tx == nil || s.store == nil {
		return public.Item{}, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "database transactor is not configured")
	}

	var created public.Item
	if txErr := s.tx.WithinTenantTx(ctx, in.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		return s.createItemTx(txCtx, tx, candidate, &created)
	}); txErr != nil {
		return public.Item{}, txErr
	}
	if s.itemsCreated != nil {
		s.itemsCreated.Add(ctx, 1)
	}
	return created, nil
}

// ListItems reads tenant-scoped items inside a FORCE RLS read-only transaction.
func (s *Service) ListItems(ctx context.Context, tenantID uuid.UUID, limit int32) ([]public.Item, error) {
	if tenantID == uuid.Nil() {
		return nil, apperr.FieldError(public.CodeInvalidInput, "tenant_id is required", "tenant_id", apperr.ViolationRequired, "tenant_id is required")
	}
	clamped, err := pagination.ValidatePageSize(limit, pagination.DefaultPageSize, pagination.MaxPageSize)
	if err != nil {
		return nil, err
	}
	if s.tx == nil || s.store == nil {
		return []public.Item{}, nil
	}

	var out []public.Item
	err = s.tx.WithinTenantRead(ctx, tenantID, func(txCtx context.Context, r db.Reader) error {
		items, listErr := s.store.ListItems(txCtx, r, store.ListItemsParams{
			TenantID: tenantID,
			Limit:    clamped,
		})
		if listErr != nil {
			return listErr
		}
		out = items
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// HandleItemCreatedTx processes template.item.created.v1 inside the tenant-scoped ACID inbox transaction managed by kernel/events.
func (s *Service) HandleItemCreatedTx(ctx context.Context, tx db.Tx, evt events.StoredEvent) error {
	var payload public.ItemCreatedV1
	if len(evt.Payload) > 0 {
		if err := json.Unmarshal(evt.Payload, &payload); err != nil {
			return apperr.WrapFieldError(err, public.CodeInvalidInput, "invalid item created event payload", "payload", apperr.ViolationInvalidSyntax, "must be valid JSON")
		}
	}
	tenantID := payload.TenantID
	if tenantID == uuid.Nil() {
		tenantID = evt.TenantID
	}
	if tenantID == uuid.Nil() {
		return apperr.FieldError(public.CodeInvalidInput, "event tenant_id is required", "tenant_id", apperr.ViolationRequired, "tenant_id is required")
	}
	if s.store == nil {
		return nil
	}
	count, err := s.store.CountItems(ctx, tx, tenantID)
	if err != nil {
		return err
	}
	s.logger.DebugContext(ctx, "template_item_created_event_processed",
		slog.String("event_id", evt.ID.String()),
		slog.String("tenant_id", tenantID.String()),
		slog.Int64("item_count", count),
	)
	return nil
}

// SyncItem executes background reconciliation for a single tenant item.
func (s *Service) SyncItem(ctx context.Context, tenantID, itemID uuid.UUID) error {
	if tenantID == uuid.Nil() || itemID == uuid.Nil() {
		return nil
	}
	_, err := s.ListItems(ctx, tenantID, 1)
	return err
}

func (s *Service) createItemTx(txCtx context.Context, tx db.Tx, candidate domain.Item, out *public.Item) error {
	count, err := s.store.CountItems(txCtx, tx, candidate.TenantID)
	if err != nil {
		return err
	}
	if quotaErr := domain.CheckTenantQuota(count, s.opts.MaxItemsPerTenant); quotaErr != nil {
		return quotaErr
	}
	saved, err := s.store.InsertItem(txCtx, tx, candidate.ToPublic())
	if err != nil {
		return err
	}
	*out = saved
	return s.emitItemCreatedEffects(txCtx, tx, saved)
}

func (s *Service) emitItemCreatedEffects(txCtx context.Context, tx db.Tx, saved public.Item) error {
	if s.events != nil {
		if err := s.events.PublishTx(txCtx, tx, events.Envelope{
			ID:       uuid.NewV7(),
			Source:   public.EventSource,
			Type:     public.EventItemCreatedV1,
			Scope:    events.ScopeTenant,
			TenantID: saved.TenantID,
			Subject:  saved.ID.String(),
			Time:     saved.CreatedAt,
			Data: public.ItemCreatedV1{
				ItemID:    saved.ID.UUID(),
				TenantID:  saved.TenantID,
				Name:      saved.Name,
				CreatedBy: saved.CreatedBy,
				CreatedAt: saved.CreatedAt,
			},
		}); err != nil {
			return err
		}
	}
	if s.jobs != nil {
		if _, err := s.jobs.InsertTx(txCtx, tx, SyncItemJobArgs{
			TenantID: saved.TenantID,
			ItemID:   saved.ID.UUID(),
		}, &jobs.InsertOpts{Queue: QueueName}); err != nil {
			return err
		}
	}
	return nil
}

func newItemsCreatedCounter(mp metric.MeterProvider, logger *slog.Logger) metric.Int64Counter {
	if mp == nil {
		mp = otel.GetMeterProvider()
	}
	counter, err := mp.Meter(telemetryScope).Int64Counter(
		metricItemsCreated,
		metric.WithDescription("Total template items created."),
	)
	if err != nil {
		logger.Warn("template_metric_init_failed", slog.String("metric", metricItemsCreated), slog.String("error", err.Error()))
	}
	return counter
}
