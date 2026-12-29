package schedule

import (
	"context"
	"errors"
	"log/slog"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

const (
	scheduleQueue           = "agentcore_schedule"
	scheduleScanLimit       = 64
	scheduleDeliverTimeout  = 10 * time.Second
	scheduleDeliverySweepID = "agentsession.schedule_delivery"
)

// Worker discovers routing metadata outside tenant transactions. The
// authorizer is supplied only by assemblies supporting background user input.
type Worker struct {
	Reader    db.SystemReadRunner
	Pool      db.TenantTransactor
	Store     *store.Store
	Delivery  turncontrol.SystemDelivery
	Authorize func(ctx context.Context, tenant, owner, conversation uuid.UUID) error
	Logger    *slog.Logger
}

func (w *Worker) Register(reg *jobs.Registry) {
	reg.DefineQueueIfAbsent(scheduleQueue, 1)
	timers := jobs.ScheduleService{Topic: store.ScheduleTopic}
	timers.RegisterIsolatedScan(reg, w.Reader, scheduleQueue, time.Second, 30*time.Second, scheduleScanLimit, w.Visit)
	if w.Delivery != nil {
		jobs.RegisterIsolatedTicker(reg, scheduleDeliverySweepID, scheduleQueue, 2*time.Second, 30*time.Second, w.SweepPendingDeliveries)
	}
}

func (w *Worker) Visit(ctx context.Context, key jobs.DueTimer) error {
	if w.Authorize == nil {
		return errors.New("schedule authorization unavailable")
	}
	var targets []store.ScheduleCandidate
	err := w.Pool.WithinTenantRead(ctx, key.TenantID, func(ctx context.Context, r db.Reader) error {
		var readErr error
		targets, readErr = w.Store.ScheduleCandidates(ctx, r, key.TenantID, []jobs.DueTimer{key})
		return readErr
	})
	if err != nil {
		return err
	}
	target := targets[0].Target
	// Missing owners can only enter the locked orphan-cleanup branch.
	if target.Owner != uuid.Nil() {
		if err = w.Authorize(ctx, target.Tenant, target.Owner, target.Conversation); err != nil {
			return err
		}
	}
	var recorded *store.ScheduleDelivery
	var fired bool
	err = w.Pool.WithinTenantTx(ctx, target.Tenant, nil, func(ctx context.Context, tx db.Tx) error {
		var fireErr error
		recorded, fired, fireErr = w.Store.FireScheduleDelivery(ctx, tx, targets[0])
		return fireErr
	})
	if err != nil || !fired || recorded == nil || w.Delivery == nil {
		return err
	}
	// The occurrence is durably persisted in agent_session_schedule_deliveries.
	// Best-effort immediate delivery here; SweepPendingDeliveries retries any conflict or transient failure.
	if deliverErr := w.deliver(ctx, target.Tenant, recorded.Session, recorded.ID, recorded.Sequence); deliverErr != nil && !errors.Is(deliverErr, store.ErrTurnConflict) {
		w.log().WarnContext(ctx, "schedule immediate delivery deferred to sweep",
			slog.String("tenant_id", target.Tenant.String()),
			slog.String("session_id", recorded.Session.String()),
			slog.String("schedule_id", recorded.ID.String()),
			slog.Int64("fire_seq", recorded.Sequence),
			slog.Any("error", deliverErr),
		)
	}
	return nil
}

// SweepPendingDeliveries scans durable schedule occurrences and delivers any that
// missed immediate dispatch (for example due to closing/cancel conflicts or restarts).
func (w *Worker) SweepPendingDeliveries(ctx context.Context, cursor *store.PendingScheduleDeliveryKey) (bool, error) {
	if w.Delivery == nil || w.Reader == nil || w.Store == nil {
		return false, nil
	}
	var after *store.PendingScheduleDeliveryKey
	if cursor != nil && cursor.TenantID != uuid.Nil() {
		after = cursor
	}
	page, err := w.Store.ScanPendingScheduleDeliveries(ctx, w.Reader, after, scheduleScanLimit)
	if err != nil {
		return false, err
	}
	var failures []error
	for _, row := range page {
		if err = ctx.Err(); err != nil {
			return false, err
		}
		if deliverErr := w.deliver(ctx, row.TenantID, row.Session, row.ScheduleID, row.FireSeq); deliverErr != nil && !errors.Is(deliverErr, store.ErrTurnConflict) {
			w.log().WarnContext(ctx, "schedule delivery sweep failed",
				slog.String("tenant_id", row.TenantID.String()),
				slog.String("session_id", row.Session.String()),
				slog.String("schedule_id", row.ScheduleID.String()),
				slog.Int64("fire_seq", row.FireSeq),
				slog.Any("error", deliverErr),
			)
			failures = append(failures, deliverErr)
		}
		if cursor != nil {
			*cursor = row
		}
	}
	return len(page) == scheduleScanLimit, errors.Join(failures...)
}

func (w *Worker) deliver(ctx context.Context, tenant uuid.UUID, session public.SessionID, scheduleID uuid.UUID, fireSeq int64) error {
	opCtx, cancel := context.WithTimeout(ctx, scheduleDeliverTimeout)
	defer cancel()
	return w.Delivery.DeliverScheduleDelivery(
		opCtx,
		store.TurnKey{TenantID: tenant, SessionID: session},
		turncontrol.ScheduleDeliveryControl{ScheduleID: scheduleID, FireSeq: fireSeq},
	)
}

func (w *Worker) log() *slog.Logger {
	if w.Logger != nil {
		return w.Logger
	}
	return slog.New(slog.DiscardHandler)
}
