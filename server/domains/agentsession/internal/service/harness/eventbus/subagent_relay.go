package eventbus

import (
	"context"
	"errors"
	"log/slog"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sweep"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const DefaultSubagentRelayInterval = 3 * time.Second

var (
	ErrSubagentRelayNotConfigured   = errors.New("eventbus: subagent notification relay requires primary pool, store, and system delivery")
	ErrSubagentOpeningNotConfigured = errors.New("eventbus: subagent opening delivery is not configured")
	ErrSubagentStartPending         = error(subagentStartPendingError{})
)

type subagentStartPendingError struct{}

// SubagentRelayConfig configures SubagentNotificationRelay sweep cadence and operational bounds.
type SubagentRelayConfig struct {
	SweepInterval    time.Duration
	ScanBatchSize    int32
	MaxPagesPerSweep int
	SweepBudget      time.Duration
	OpTimeout        time.Duration
	DeliverOpening   func(context.Context, store.SubagentStart) error
	Logger           *slog.Logger
	Now              func() time.Time
}

// SubagentRelaySweepReport summarizes one cross-tenant fallback sweep of pending subagent notifications.
type SubagentRelaySweepReport struct {
	sweep.Report
	Relayed  int
	Deferred int
	Errors   int
}

// SubagentNotificationRelay delivers durable child-to-parent subagent notifications from primary PG
// to the parent session's Redis SystemControl queue without holding cross-session database locks.
type SubagentNotificationRelay struct {
	loops        sweep.Group
	pass         *sweep.Pass[store.SubagentNotificationCursor, store.PendingSubagentNotificationRef]
	sysReader    db.SystemReadRunner
	primaryPool  db.TenantTransactor
	primaryStore *store.Store
	delivery     turncontrol.SystemDelivery
	cfg          SubagentRelayConfig
}

func (subagentStartPendingError) Error() string {
	return "eventbus: subagent opening task is still pending confirmation"
}

func (subagentStartPendingError) Unwrap() error {
	return store.ErrTurnConflict
}

// NewSubagentNotificationRelay constructs a relay for public.agent_session_subagent_notifications.
func NewSubagentNotificationRelay(
	sysReader db.SystemReadRunner,
	primaryPool db.TenantTransactor,
	primaryStore *store.Store,
	delivery turncontrol.SystemDelivery,
	cfg SubagentRelayConfig,
) *SubagentNotificationRelay {
	if primaryStore == nil {
		primaryStore = store.New()
	}
	cfg.Logger = eventLogger(cfg.Logger)
	cfg.SweepInterval = positiveOr(cfg.SweepInterval, DefaultSubagentRelayInterval)
	cfg.ScanBatchSize = positiveOr(cfg.ScanBatchSize, DefaultRelayBatchSize)
	cfg.MaxPagesPerSweep = positiveOr(cfg.MaxPagesPerSweep, DefaultMaxPagesPerSweep)
	cfg.SweepBudget = positiveOr(cfg.SweepBudget, DefaultSweepBudget)
	cfg.OpTimeout = positiveOr(cfg.OpTimeout, DefaultRelayOpTimeout)
	r := &SubagentNotificationRelay{
		sysReader:    sysReader,
		primaryPool:  primaryPool,
		primaryStore: primaryStore,
		delivery:     delivery,
		cfg:          cfg,
	}
	if sysReader != nil {
		r.pass = sweep.New(sysReader, r.scanPendingPage)
	}
	return r
}

// Start launches the bounded fallback sweep loop for pending subagent notifications.
func (r *SubagentNotificationRelay) Start(ctx context.Context) error {
	if !r.configured() {
		return ErrSubagentRelayNotConfigured
	}
	if r.pass == nil {
		return nil
	}
	return r.loops.Start(ctx, sweep.Every(r.cfg.SweepInterval, r.cfg.Logger, r.SweepPendingNotifications))
}

// Stop halts the background sweep loop.
func (r *SubagentNotificationRelay) Stop(ctx context.Context) error {
	if r == nil {
		return nil
	}
	return r.loops.Stop(ctx)
}

// RelayNotification loads one pending notification row and delivers its SystemControl to parentSessionID.
// When a created notification corresponds to a pending child opening obligation, it delivers the
// opening task first and keeps the created anchor retained until primary PG confirms settlement.
func (r *SubagentNotificationRelay) RelayNotification(
	ctx context.Context,
	tenantID uuid.UUID,
	parentSessionID public.SessionID,
	sourceEventID string,
) error {
	if !r.configured() {
		return ErrSubagentRelayNotConfigured
	}
	return r.relayOne(ctx, tenantID, parentSessionID, sourceEventID)
}

// SweepPendingNotifications runs one bounded cross-tenant fallback sweep pass.
func (r *SubagentNotificationRelay) SweepPendingNotifications(ctx context.Context) (SubagentRelaySweepReport, error) {
	if !r.configured() || r.pass == nil {
		return SubagentRelaySweepReport{}, ErrSubagentRelayNotConfigured
	}
	var report SubagentRelaySweepReport
	stats, err := r.pass.Run(ctx, r.cfg.Now, r.cfg.MaxPagesPerSweep, r.cfg.SweepBudget, r.cfg.OpTimeout,
		func(c context.Context, _ time.Time, refs []store.PendingSubagentNotificationRef, firstPage bool) *store.SubagentNotificationCursor {
			var last *store.SubagentNotificationCursor
			for _, ref := range refs {
				if c.Err() != nil {
					break
				}
				relayErr := r.relayOne(c, ref.TenantID, ref.ParentSessionID, ref.SourceEventID)
				switch {
				case relayErr == nil:
					report.Relayed++
				case errors.Is(relayErr, store.ErrTurnConflict):
					report.Deferred++
				default:
					report.Errors++
					r.cfg.Logger.WarnContext(c, "subagent notification relay sweep failed",
						slog.String("tenant_id", ref.TenantID.String()),
						slog.String("parent_session_id", ref.ParentSessionID.String()),
						slog.String("source_event_id", ref.SourceEventID),
						slog.Any("error", relayErr),
					)
				}
				if !sweep.CanAdvance(c, firstPage && last == nil) {
					break
				}
				last = &store.SubagentNotificationCursor{
					CreatedAt:       ref.CreatedAt,
					TenantID:        ref.TenantID,
					ParentSessionID: ref.ParentSessionID,
					SourceEventID:   ref.SourceEventID,
				}
			}
			return last
		})
	report.Report = stats
	return report, err
}

func (r *SubagentNotificationRelay) configured() bool {
	return r != nil && r.primaryPool != nil && r.primaryStore != nil && r.delivery != nil
}

func (r *SubagentNotificationRelay) relayOne(
	ctx context.Context,
	tenantID uuid.UUID,
	parentSessionID public.SessionID,
	sourceEventID string,
) error {
	notif, found, err := r.loadNotification(ctx, tenantID, parentSessionID, sourceEventID)
	if err != nil || !found {
		return err
	}
	opCtx, cancel := context.WithTimeout(ctx, r.cfg.OpTimeout)
	defer cancel()
	if err = r.ensureOpeningDelivered(opCtx, notif); err != nil {
		return err
	}
	return r.delivery.DeliverSubagentNotification(opCtx, store.TurnKey{
		TenantID:  notif.TenantID,
		SessionID: notif.ParentSessionID,
	}, turncontrol.SubagentNotificationControl{
		SourceEventID: notif.SourceEventID,
		Kind:          string(notif.Kind),
	})
}

func (r *SubagentNotificationRelay) ensureOpeningDelivered(ctx context.Context, notif domain.SubagentNotification) error {
	if notif.Kind != domain.SubagentNotificationKindCreated {
		return nil
	}
	start, hasStart, err := r.loadSubagentStart(ctx, notif.TenantID, notif.ChildSessionID)
	if err != nil || !hasStart || start.State != store.SubagentStartStatePending {
		return err
	}
	if r.cfg.DeliverOpening == nil {
		return ErrSubagentOpeningNotConfigured
	}
	if err = r.cfg.DeliverOpening(ctx, start); err != nil {
		return err
	}
	return ErrSubagentStartPending
}

func (r *SubagentNotificationRelay) scanPendingPage(
	ctx context.Context,
	reader db.GlobalReader,
	cutoff time.Time,
	after *store.SubagentNotificationCursor,
) ([]store.PendingSubagentNotificationRef, *store.SubagentNotificationCursor, error) {
	return r.primaryStore.ScanPendingSubagentNotifications(ctx, reader, store.ScanPendingSubagentNotificationsParams{
		Cutoff: cutoff,
		After:  after,
		Limit:  r.cfg.ScanBatchSize,
	})
}

func (r *SubagentNotificationRelay) loadNotification(
	ctx context.Context,
	tenantID uuid.UUID,
	parentSessionID public.SessionID,
	sourceEventID string,
) (domain.SubagentNotification, bool, error) {
	opCtx, cancel := context.WithTimeout(ctx, r.cfg.OpTimeout)
	defer cancel()
	return readOne(opCtx, r.primaryPool, tenantID, func(c context.Context, reader db.Reader) (domain.SubagentNotification, bool, error) {
		return r.primaryStore.GetSubagentNotification(c, reader, tenantID, parentSessionID, sourceEventID)
	})
}

func (r *SubagentNotificationRelay) loadSubagentStart(
	ctx context.Context,
	tenantID uuid.UUID,
	childSessionID public.SessionID,
) (store.SubagentStart, bool, error) {
	return readOne(ctx, r.primaryPool, tenantID, func(c context.Context, reader db.Reader) (store.SubagentStart, bool, error) {
		return r.primaryStore.GetSubagentStartByChild(c, reader, tenantID, childSessionID)
	})
}
