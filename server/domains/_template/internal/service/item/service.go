// Package item coordinates team-scoped template item use cases and their transactional side effects.
package item

import (
	"context"
	"encoding/json/v2"
	"log/slog"
	"time"
	"uuid"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/domains/_template/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/_template/internal/ports"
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
	defaultMaxItemsPerTeam = 100
	telemetryScope         = "memoh.template"
)

var _ public.API = (*Service)(nil)

// Options configures item service limits without duplicating root Config structs.
type Options struct {
	MaxItemsPerTeam int
}

// Dependencies bundles narrow runtime ports and telemetry providers for Service.
type Dependencies struct {
	TeamTx         db.TeamTransactor
	Repo           ports.ItemRepo
	Events         events.Publisher
	Jobs           jobs.Enqueuer
	Flags          flags.Evaluator
	Metrics        ports.MetricsRecorder
	TracerProvider trace.TracerProvider
	Logger         *slog.Logger
	Now            func() time.Time
}

// Service coordinates transactions, domain invariants, outbox events, background jobs, and pagination.
type Service struct {
	opts    Options
	tx      db.TeamTransactor
	repo    ports.ItemRepo
	events  events.Publisher
	jobs    jobs.Enqueuer
	flags   flags.Evaluator
	metrics ports.MetricsRecorder
	logger  *slog.Logger
	tracer  trace.Tracer
	now     func() time.Time
}

// New constructs a template item Service.
func New(opts Options, deps Dependencies) *Service {
	if opts.MaxItemsPerTeam <= 0 {
		opts.MaxItemsPerTeam = defaultMaxItemsPerTeam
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
		opts:    opts,
		tx:      deps.TeamTx,
		repo:    deps.Repo,
		events:  deps.Events,
		jobs:    deps.Jobs,
		flags:   deps.Flags,
		metrics: deps.Metrics,
		logger:  logger,
		tracer:  tracerProvider.Tracer(telemetryScope),
		now:     nowFn,
	}
}

// CreateItem validates invariants, checks feature flags, persists the item inside WithinTeamTx,
// and atomically publishes a CloudEvent plus a background job.
func (s *Service) CreateItem(ctx context.Context, in public.CreateItemInput) (public.Item, error) {
	ctx, span := s.tracer.Start(ctx, "template.CreateItem")
	defer span.End()

	candidate, err := domain.NewItem(in.TeamID, in.ActorID, in.Name, s.now())
	if err != nil {
		return public.Item{}, err
	}
	if s.flags != nil && !s.flags.IsReleaseEnabled(ctx, FlagEnableTemplateWrites, in.TeamID, true) {
		return public.Item{}, apperr.New(apperr.KindPermissionDenied, public.CodeFeatureBlocked, "template item creation is currently disabled")
	}
	if s.tx == nil || s.repo == nil {
		return public.Item{}, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "database transactor is not configured")
	}

	var created public.Item
	if txErr := s.tx.WithinTeamTx(ctx, in.TeamID, nil, func(txCtx context.Context, tx db.Tx) error {
		return s.createItemTx(txCtx, tx, candidate, &created)
	}); txErr != nil {
		return public.Item{}, txErr
	}
	if s.metrics != nil {
		s.metrics.RecordItemCreated(ctx)
	}
	return created, nil
}

// ListItems reads team-scoped items inside a FORCE RLS read-only transaction.
func (s *Service) ListItems(ctx context.Context, teamID uuid.UUID, limit int32) ([]public.Item, error) {
	if teamID == uuid.Nil() {
		return nil, apperr.FieldError(public.CodeInvalidInput, "team_id is required", "team_id", apperr.ViolationRequired, "team_id is required")
	}
	clamped, err := pagination.ValidatePageSize(limit, pagination.DefaultPageSize, pagination.MaxPageSize)
	if err != nil {
		return nil, err
	}
	if s.tx == nil || s.repo == nil {
		return []public.Item{}, nil
	}

	var out []public.Item
	err = s.tx.WithinTeamRead(ctx, teamID, func(txCtx context.Context, r db.Reader) error {
		items, listErr := s.repo.ListItems(txCtx, r, teamID, clamped)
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

// HandleItemCreatedTx processes template.item.created.v1 inside the team-scoped ACID inbox transaction managed by kernel/events.
func (s *Service) HandleItemCreatedTx(ctx context.Context, tx db.Tx, evt events.StoredEvent) error {
	var payload public.ItemCreatedV1
	if len(evt.Payload) > 0 {
		if err := json.Unmarshal(evt.Payload, &payload); err != nil {
			return apperr.WrapFieldError(err, public.CodeInvalidInput, "invalid item created event payload", "payload", apperr.ViolationInvalidSyntax, "must be valid JSON")
		}
	}
	teamID := payload.TeamID
	if teamID == uuid.Nil() {
		teamID = evt.TeamID
	}
	if teamID == uuid.Nil() {
		return apperr.FieldError(public.CodeInvalidInput, "event team_id is required", "team_id", apperr.ViolationRequired, "team_id is required")
	}
	if s.repo == nil {
		return nil
	}
	count, err := s.repo.CountItems(ctx, tx, teamID)
	if err != nil {
		return err
	}
	s.logger.DebugContext(ctx, "template_item_created_event_processed",
		slog.String("event_id", evt.ID.String()),
		slog.String("team_id", teamID.String()),
		slog.Int64("item_count", count),
	)
	return nil
}

// SyncItem executes background reconciliation for a single team item.
func (s *Service) SyncItem(ctx context.Context, teamID, itemID uuid.UUID) error {
	if teamID == uuid.Nil() || itemID == uuid.Nil() {
		return nil
	}
	_, err := s.ListItems(ctx, teamID, 1)
	return err
}

func (s *Service) createItemTx(txCtx context.Context, tx db.Tx, candidate domain.Item, out *public.Item) error {
	count, err := s.repo.CountItems(txCtx, tx, candidate.TeamID)
	if err != nil {
		return err
	}
	if quotaErr := domain.CheckTeamQuota(count, s.opts.MaxItemsPerTeam); quotaErr != nil {
		return quotaErr
	}
	saved, err := s.repo.InsertItem(txCtx, tx, candidate.ToPublic())
	if err != nil {
		return err
	}
	*out = saved
	return s.emitItemCreatedEffects(txCtx, tx, saved)
}

func (s *Service) emitItemCreatedEffects(txCtx context.Context, tx db.Tx, saved public.Item) error {
	if s.events != nil {
		if err := s.events.PublishTx(txCtx, tx, events.Envelope{
			ID:      uuid.NewV7(),
			Source:  public.EventSource,
			Type:    public.EventItemCreatedV1,
			Scope:   events.ScopeTenant,
			TeamID:  saved.TeamID,
			Subject: saved.ID.String(),
			Time:    saved.CreatedAt,
			Data: public.ItemCreatedV1{
				ItemID:    saved.ID.UUID(),
				TeamID:    saved.TeamID,
				Name:      saved.Name,
				CreatedBy: saved.CreatedBy,
				CreatedAt: saved.CreatedAt,
			},
		}); err != nil {
			return err
		}
	}
	if s.jobs != nil {
		if _, err := s.jobs.InsertTx(txCtx, tx, ports.SyncItemJobArgs{
			TeamID: saved.TeamID,
			ItemID: saved.ID.UUID(),
		}, &jobs.InsertOpts{Queue: ports.QueueName}); err != nil {
			return err
		}
	}
	return nil
}
