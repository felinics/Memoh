// Package inbox implements personal in-app notification inbox writes/queries
// and 4NF per-channel user notification preferences.
package inbox

import (
	"context"
	"log/slog"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/notifications/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/notifications/public"
	notifspi "github.com/felinics/memoh/v2/server/domains/notifications/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/i18n"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

var (
	_ public.InAppWriter             = (*Service)(nil)
	_ public.PreferenceReader        = (*Service)(nil)
	_ public.ChannelPreferenceWriter = (*Service)(nil)
)

// Options configures pagination bounds for personal inbox operations.
type Options struct {
	DefaultPageSize int32
	MaxPageSize     int32
}

// Dependencies holds the narrow ports required by the personal inbox and 4NF preferences service.
type Dependencies struct {
	GlobalTx      db.GlobalTransactor
	ActorRead     db.ActorReadRunner
	Store         ports.InboxStore
	Templates     ports.InboxTemplateEngine
	Categories    *notifspi.CategoryRegistry
	Channels      *notifspi.ChannelRegistry
	Metrics       ports.MetricsRecorder
	LocaleMatcher *i18n.Matcher
	Users         iampub.DirectoryReader
	Tenants       iampub.TenantReader
	CursorSealer  *pagination.Sealer
	Logger        *slog.Logger
	Now           func() time.Time
}

// Service owns personal inbox items and 4NF per-channel notification preferences.
type Service struct {
	opts          Options
	globalTx      db.GlobalTransactor
	actorRead     db.ActorReadRunner
	store         ports.InboxStore
	templates     ports.InboxTemplateEngine
	categories    *notifspi.CategoryRegistry
	channels      *notifspi.ChannelRegistry
	metrics       ports.MetricsRecorder
	localeMatcher *i18n.Matcher
	users         iampub.DirectoryReader
	tenants       iampub.TenantReader
	cursorSealer  *pagination.Sealer
	logger        *slog.Logger
	now           func() time.Time
}

// New constructs an inbox Service with fail-safe defaults.
func New(opts Options, deps Dependencies) *Service {
	if opts.DefaultPageSize <= 0 {
		opts.DefaultPageSize = pagination.DefaultPageSize
	}
	if opts.MaxPageSize <= 0 {
		opts.MaxPageSize = pagination.MaxPageSize
	}

	categories := deps.Categories
	if categories == nil {
		categories = domain.MustDefaultCategoryRegistry()
	}
	channels := deps.Channels
	if channels == nil {
		channels = domain.MustDefaultChannelRegistry()
	}
	metricsRec := deps.Metrics
	if metricsRec == nil {
		metricsRec = ports.NopMetricsRecorder{}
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

	actorRead := deps.ActorRead
	if actorRead == nil {
		actorRead, _ = deps.GlobalTx.(db.ActorReadRunner)
	}
	return &Service{
		opts:          opts,
		globalTx:      deps.GlobalTx,
		actorRead:     actorRead,
		store:         deps.Store,
		templates:     deps.Templates,
		categories:    categories,
		channels:      channels,
		metrics:       metricsRec,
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
