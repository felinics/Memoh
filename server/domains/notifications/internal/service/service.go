// Package service implements personal in-app notification inbox writes/queries,
// 4NF per-channel user notification preferences, CloudEvents subscribers,
// and periodic retention cleanup.
package service

import (
	"context"
	"log/slog"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/store"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/templates"
	"github.com/felinics/memoh/v2/server/domains/notifications/public"
	notifspi "github.com/felinics/memoh/v2/server/domains/notifications/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/i18n"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

const (
	defaultInboxRetention          = 90 * 24 * time.Hour
	defaultTenantCleanupBatchLimit = int32(2000)
)

var (
	_ public.InAppWriter             = (*Service)(nil)
	_ public.PreferenceReader        = (*Service)(nil)
	_ public.ChannelPreferenceWriter = (*Service)(nil)
)

// Options configures pagination bounds, retention duration, and cleanup batching.
type Options struct {
	DefaultPageSize         int32
	MaxPageSize             int32
	InboxRetention          time.Duration
	TenantCleanupBatchLimit int32
}

// Dependencies holds concrete collaborators and cross-domain readers required by Service.
type Dependencies struct {
	GlobalTx      db.GlobalTransactor
	ActorRead     db.ActorReadRunner
	WorkerTx      db.GlobalTransactor
	Store         *store.Store
	Templates     *templates.Engine
	Categories    *notifspi.CategoryRegistry
	Channels      *notifspi.ChannelRegistry
	Metrics       *metrics.Recorder
	LocaleMatcher *i18n.Matcher
	Users         iampub.DirectoryReader
	Tenants       iampub.TenantReader
	CursorSealer  *pagination.Sealer
	Logger        *slog.Logger
	Now           func() time.Time
}

// Service owns personal inbox items, 4NF per-channel preferences, event subscribers, and retention cleanup.
type Service struct {
	opts          Options
	globalTx      db.GlobalTransactor
	actorRead     db.ActorReadRunner
	workerTx      db.GlobalTransactor
	store         *store.Store
	templates     *templates.Engine
	categories    *notifspi.CategoryRegistry
	channels      *notifspi.ChannelRegistry
	metrics       *metrics.Recorder
	localeMatcher *i18n.Matcher
	users         iampub.DirectoryReader
	tenants       iampub.TenantReader
	cursorSealer  *pagination.Sealer
	logger        *slog.Logger
	now           func() time.Time
}

// New constructs a notifications Service with fail-safe defaults.
func New(opts Options, deps Dependencies) *Service {
	opts = normalizeOptions(opts)
	categories := deps.Categories
	if categories == nil {
		categories = domain.MustDefaultCategoryRegistry()
	}
	channels := deps.Channels
	if channels == nil {
		channels = domain.MustDefaultChannelRegistry()
	}
	matcher := deps.LocaleMatcher
	if matcher == nil {
		matcher = i18n.DefaultMatcher()
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	workerTx := deps.WorkerTx
	if workerTx == nil {
		workerTx = deps.GlobalTx
	}

	return &Service{
		opts:          opts,
		globalTx:      deps.GlobalTx,
		actorRead:     deps.ActorRead,
		workerTx:      workerTx,
		store:         deps.Store,
		templates:     deps.Templates,
		categories:    categories,
		channels:      channels,
		metrics:       deps.Metrics,
		localeMatcher: matcher,
		users:         deps.Users,
		tenants:       deps.Tenants,
		cursorSealer:  deps.CursorSealer,
		logger:        logger,
		now:           nowFn,
	}
}

func (s *Service) withActorTx(ctx context.Context, userID uuid.UUID, fn func(context.Context, db.GlobalTx) error) error {
	if s.store == nil || s.globalTx == nil {
		return apperr.New(apperr.KindInternal, public.CodeStoreFailed, "notification persistence is not configured")
	}
	return s.globalTx.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		return db.WithActorScope(txCtx, tx, userID, func(aCtx context.Context) error {
			return fn(aCtx, tx)
		})
	})
}

func (s *Service) withActorRead(ctx context.Context, userID uuid.UUID, fn func(context.Context, db.GlobalReader) error) error {
	if s.store == nil || (s.actorRead == nil && s.globalTx == nil) {
		return apperr.New(apperr.KindInternal, public.CodeStoreFailed, "notification persistence is not configured")
	}
	if s.actorRead != nil {
		return s.actorRead.WithinActorRead(ctx, userID, fn)
	}
	return s.globalTx.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		return db.WithActorScope(txCtx, tx, userID, func(aCtx context.Context) error {
			return fn(aCtx, tx)
		})
	})
}

func (s *Service) withSingleActorRead(ctx context.Context, userID uuid.UUID, fn func(context.Context, db.GlobalReader) error) error {
	if s.store == nil || (s.actorRead == nil && s.globalTx == nil) {
		return apperr.New(apperr.KindInternal, public.CodeStoreFailed, "notification persistence is not configured")
	}
	if s.actorRead != nil {
		return db.SingleActorRead(ctx, s.actorRead, userID, fn)
	}
	return s.globalTx.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		return db.WithActorScope(txCtx, tx, userID, func(aCtx context.Context) error {
			return fn(aCtx, tx)
		})
	})
}

func (s *Service) withWorkerGlobalTx(ctx context.Context, fn func(context.Context, db.GlobalTx) error) error {
	if s.workerTx == nil {
		return apperr.New(apperr.KindInternal, public.CodeStoreFailed, "notification transaction runner is not configured")
	}
	return s.workerTx.WithinGlobalTx(ctx, nil, fn)
}

func normalizeOptions(opts Options) Options {
	if opts.DefaultPageSize <= 0 {
		opts.DefaultPageSize = pagination.DefaultPageSize
	}
	if opts.MaxPageSize <= 0 {
		opts.MaxPageSize = pagination.MaxPageSize
	}
	if opts.InboxRetention <= 0 {
		opts.InboxRetention = defaultInboxRetention
	}
	if opts.TenantCleanupBatchLimit <= 0 {
		opts.TenantCleanupBatchLimit = defaultTenantCleanupBatchLimit
	}
	return opts
}
