package eventbus

import (
	"context"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"slices"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sweep"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	// DefaultDynamicRelayInterval is the fallback sweep cadence for unacknowledged dynamic event intents.
	DefaultDynamicRelayInterval = 3 * time.Second
)

var (
	// ErrDynamicRelayNotConfigured reports missing primary pool or store on DynamicEventRelay.
	ErrDynamicRelayNotConfigured = errors.New("eventbus: dynamic event relay requires primary pool and store")
	// ErrOwnerWaitActive signals that the owner session is currently waiting explicitly on this event
	// or execution, so owner-side background notification should defer until that wait settles.
	ErrOwnerWaitActive = errors.New("eventbus: owner session has an active wait for this event")
)

// DynamicRelayConfig configures DynamicEventRelay sweep cadence and operational bounds.
type DynamicRelayConfig struct {
	SweepInterval    time.Duration
	ScanBatchSize    int32
	MaxPagesPerSweep int
	SweepBudget      time.Duration
	OpTimeout        time.Duration
	Logger           *slog.Logger
	Now              func() time.Time
}

// DynamicRelaySweepReport summarizes one cross-tenant fallback sweep of pending dynamic event intents.
type DynamicRelaySweepReport struct {
	sweep.Report
	Relayed  int
	Deferred int
	Errors   int
}

// DynamicEventRelay unifies durable primary-DB dynamic event intents across BOTH:
//  1. Publication to AgentEventBus (waking explicit await_event listeners + 24h retention), and
//  2. Owner-session notification delivery (e.g. terminal_exited with notify_on_exit=true),
//
// guaranteeing crash-safe, race-free at-least-once delivery with exactly-once state effect.
type DynamicEventRelay struct {
	loops        sweep.Group
	pass         *sweep.Pass[store.DynamicEventIntentCursor, store.PendingDynamicEventIntentRef]
	sysReader    db.SystemReadRunner
	primaryPool  db.TenantTransactor
	primaryStore *store.Store
	bus          *AgentEventBus
	delivery     turncontrol.SystemDelivery
	cfg          DynamicRelayConfig
}

// NewDynamicEventRelay constructs a unified relay for primary-DB dynamic event intents.
// sysReader may be nil in unit tests that invoke RelayEvent directly.
// bus may have DynamicEnabled()==false (in which case only owner notification runs).
func NewDynamicEventRelay(
	sysReader db.SystemReadRunner,
	primaryPool db.TenantTransactor,
	primaryStore *store.Store,
	bus *AgentEventBus,
	delivery turncontrol.SystemDelivery,
	cfg DynamicRelayConfig,
) *DynamicEventRelay {
	if primaryStore == nil {
		primaryStore = store.New()
	}
	cfg.Logger = eventLogger(cfg.Logger)
	cfg.SweepInterval = positiveOr(cfg.SweepInterval, DefaultDynamicRelayInterval)
	cfg.ScanBatchSize = positiveOr(cfg.ScanBatchSize, DefaultRelayBatchSize)
	cfg.MaxPagesPerSweep = positiveOr(cfg.MaxPagesPerSweep, DefaultMaxPagesPerSweep)
	cfg.SweepBudget = positiveOr(cfg.SweepBudget, DefaultSweepBudget)
	cfg.OpTimeout = positiveOr(cfg.OpTimeout, DefaultRelayOpTimeout)
	r := &DynamicEventRelay{
		sysReader:    sysReader,
		primaryPool:  primaryPool,
		primaryStore: primaryStore,
		bus:          bus,
		delivery:     delivery,
		cfg:          cfg,
	}
	if sysReader != nil {
		r.pass = sweep.New(sysReader, r.scanPendingPage)
	}
	return r
}

// Start launches the bounded fallback sweep loop for pending dynamic event intents.
func (r *DynamicEventRelay) Start(ctx context.Context) error {
	if !r.configured() {
		return ErrDynamicRelayNotConfigured
	}
	if r.pass == nil {
		return nil
	}
	return r.loops.Start(ctx, sweep.Every(r.cfg.SweepInterval, r.cfg.Logger, r.SweepPendingIntents))
}

// Stop halts the background sweep loop.
func (r *DynamicEventRelay) Stop(ctx context.Context) error {
	if r == nil {
		return nil
	}
	return r.loops.Stop(ctx)
}

// RelayEvent executes both legs (EventBus publication + optional owner notification) for one
// durable intent (tenantID, eventID). It is safe to retry arbitrarily many times.
func (r *DynamicEventRelay) RelayEvent(ctx context.Context, tenantID uuid.UUID, eventID string) error {
	if !r.configured() {
		return ErrDynamicRelayNotConfigured
	}
	intent, found, err := r.loadIntent(ctx, tenantID, eventID)
	if err != nil || !found {
		return err
	}

	// Leg 1: Publish to AgentEventBus so any explicit await_event listeners (early or late) observe it.
	if err := r.ensureEventPublished(ctx, &intent); err != nil {
		return err
	}

	// Leg 2: Deliver owner-session notification if required by the event semantics.
	if !intent.NotifyOwner {
		if intent.EventPublished || !r.bus.DynamicEnabled() {
			return r.clearOwnerNotify(ctx, tenantID, eventID)
		}
		return nil
	}

	return r.deliverOwnerNotification(ctx, intent)
}

// SweepPendingIntents runs one bounded cross-tenant fallback sweep pass.
func (r *DynamicEventRelay) SweepPendingIntents(ctx context.Context) (DynamicRelaySweepReport, error) {
	if !r.canSweep() {
		return DynamicRelaySweepReport{}, ErrDynamicRelayNotConfigured
	}
	var report DynamicRelaySweepReport
	stats, err := r.pass.Run(ctx, r.cfg.Now, r.cfg.MaxPagesPerSweep, r.cfg.SweepBudget, r.cfg.OpTimeout,
		func(c context.Context, _ time.Time, refs []store.PendingDynamicEventIntentRef, firstPage bool) *store.DynamicEventIntentCursor {
			var last *store.DynamicEventIntentCursor
			for _, ref := range refs {
				if c.Err() != nil {
					break
				}
				relayErr := r.RelayEvent(c, ref.TenantID, ref.EventID)
				switch {
				case relayErr == nil:
					report.Relayed++
				case errors.Is(relayErr, ErrOwnerWaitActive), errors.Is(relayErr, store.ErrTurnConflict):
					report.Deferred++
				default:
					report.Errors++
					r.cfg.Logger.WarnContext(c, "dynamic event relay sweep failed",
						slog.String("tenant_id", ref.TenantID.String()),
						slog.String("event_id", ref.EventID),
						slog.Any("error", relayErr),
					)
				}
				if !sweep.CanAdvance(c, firstPage && last == nil) {
					break
				}
				last = &store.DynamicEventIntentCursor{CreatedAt: ref.CreatedAt, TenantID: ref.TenantID, EventID: ref.EventID}
			}
			return last
		})
	report.Report = stats
	return report, err
}

func (r *DynamicEventRelay) configured() bool {
	return r != nil && r.primaryPool != nil && r.primaryStore != nil
}

func (r *DynamicEventRelay) canSweep() bool {
	return r.configured() && r.pass != nil
}

func (r *DynamicEventRelay) ensureEventPublished(ctx context.Context, intent *domain.DynamicEventIntent) error {
	if intent.EventPublished {
		return nil
	}
	if !r.bus.DynamicEnabled() {
		if !intent.NotifyOwner {
			return r.deleteIntent(ctx, intent.TenantID, intent.EventID)
		}
		return nil
	}
	if err := r.publishToBus(ctx, *intent); err != nil {
		return err
	}
	if err := r.markPublished(ctx, intent.TenantID, intent.EventID); err != nil {
		return err
	}
	intent.EventPublished = true
	return nil
}

func (r *DynamicEventRelay) scanPendingPage(
	ctx context.Context,
	reader db.GlobalReader,
	cutoff time.Time,
	after *store.DynamicEventIntentCursor,
) ([]store.PendingDynamicEventIntentRef, *store.DynamicEventIntentCursor, error) {
	return r.primaryStore.ScanPendingDynamicEventIntents(ctx, reader, store.ScanPendingDynamicEventIntentsParams{
		Cutoff: cutoff,
		After:  after,
		Limit:  r.cfg.ScanBatchSize,
	})
}

func (r *DynamicEventRelay) loadIntent(ctx context.Context, tenantID uuid.UUID, eventID string) (domain.DynamicEventIntent, bool, error) {
	opCtx, cancel := context.WithTimeout(ctx, r.cfg.OpTimeout)
	defer cancel()
	return readOne(opCtx, r.primaryPool, tenantID, func(c context.Context, reader db.Reader) (domain.DynamicEventIntent, bool, error) {
		return r.primaryStore.GetDynamicEventIntent(c, reader, tenantID, eventID)
	})
}

func (r *DynamicEventRelay) publishToBus(ctx context.Context, intent domain.DynamicEventIntent) error {
	opCtx, cancel := context.WithTimeout(ctx, r.cfg.OpTimeout)
	defer cancel()
	var deadline time.Time
	if intent.EventKind == eventbuspub.KindTurnStopped {
		deadline = intent.CreatedAt.Add(r.bus.cfg.DefaultEventTTL)
		now := time.Now()
		if r.cfg.Now != nil {
			now = r.cfg.Now()
		}
		if !deadline.After(now) {
			return nil
		}
	}
	_, err := r.bus.Occur(opCtx, OccurRequest{
		Deadline: deadline,
		TenantID: intent.TenantID,
		EventID:  intent.EventID,
		Payload:  intent.Payload,
	})
	return err
}

func (r *DynamicEventRelay) markPublished(ctx context.Context, tenantID uuid.UUID, eventID string) error {
	opCtx, cancel := context.WithTimeout(ctx, r.cfg.OpTimeout)
	defer cancel()
	return r.primaryPool.WithinTenantTx(opCtx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		return r.primaryStore.MarkDynamicEventIntentPublished(txCtx, tx, tenantID, eventID, explicitTime(r.cfg.Now))
	})
}

func (r *DynamicEventRelay) clearOwnerNotify(ctx context.Context, tenantID uuid.UUID, eventID string) error {
	opCtx, cancel := context.WithTimeout(ctx, r.cfg.OpTimeout)
	defer cancel()
	return r.primaryPool.WithinTenantTx(opCtx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		return r.primaryStore.ClearDynamicEventIntentOwnerNotify(txCtx, tx, tenantID, eventID, r.bus.DynamicEnabled(), explicitTime(r.cfg.Now))
	})
}

func (r *DynamicEventRelay) deleteIntent(ctx context.Context, tenantID uuid.UUID, eventID string) error {
	opCtx, cancel := context.WithTimeout(ctx, r.cfg.OpTimeout)
	defer cancel()
	return r.primaryPool.WithinTenantTx(opCtx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		return r.primaryStore.DeleteDynamicEventIntent(txCtx, tx, tenantID, eventID)
	})
}

func (r *DynamicEventRelay) deliverOwnerNotification(ctx context.Context, intent domain.DynamicEventIntent) error {
	if intent.OwnerSessionID == nil || intent.OwnerSessionID.IsZero() {
		return r.clearOwnerNotify(ctx, intent.TenantID, intent.EventID)
	}
	if intent.EventKind != eventbuspub.KindTerminalExited {
		return r.clearOwnerNotify(ctx, intent.TenantID, intent.EventID)
	}
	if r.delivery == nil {
		return errors.New("eventbus: owner notification delivery is not configured")
	}

	snapshot, origin, eligible, err := r.loadExecutionOwnerStatus(ctx, intent)
	if turncontrol.MissingSession(err) {
		return r.clearOwnerNotify(ctx, intent.TenantID, intent.EventID)
	}
	if err != nil {
		return err
	}
	if !eligible {
		return r.clearOwnerNotify(ctx, intent.TenantID, intent.EventID)
	}

	if ownerHasPendingWaitForExecution(snapshot.State.PendingCalls, intent.WorkspaceID, intent.ExecutionID, intent.EventID) {
		return ErrOwnerWaitActive
	}

	var meta domain.TerminalExitedEventPayload
	_ = json.Unmarshal(intent.Payload, &meta)
	noticeEventID := meta.EventID
	if noticeEventID == "" {
		noticeEventID = intent.EventID
	}

	opCtx, cancel := context.WithTimeout(ctx, r.cfg.OpTimeout)
	defer cancel()
	return r.delivery.DeliverExecutionUpdated(opCtx, store.TurnKey{
		TenantID:  intent.TenantID,
		SessionID: *intent.OwnerSessionID,
	}, turncontrol.ExecutionUpdatedControl{
		InstanceID:  origin.InstanceID,
		DispatchID:  origin.DispatchID,
		WorkspaceID: origin.WorkspaceID,
		ExecutionID: origin.ExecutionID,
		EventID:     noticeEventID,
		Name:        origin.Name,
	})
}

func (r *DynamicEventRelay) loadExecutionOwnerStatus(
	ctx context.Context,
	intent domain.DynamicEventIntent,
) (store.TurnSnapshotResult, store.ExecutionOwner, bool, error) {
	opCtx, cancel := context.WithTimeout(ctx, r.cfg.OpTimeout)
	defer cancel()
	var (
		snapshot store.TurnSnapshotResult
		origin   store.ExecutionOwner
		eligible bool
	)
	sessionID := *intent.OwnerSessionID
	err := r.primaryPool.WithinTenantRead(opCtx, intent.TenantID, func(rCtx context.Context, reader db.Reader) error {
		var readErr error
		snapshot, readErr = r.primaryStore.GetTurnSnapshot(rCtx, reader, store.TurnSnapshotParams{
			TenantID:  intent.TenantID,
			SessionID: sessionID,
		})
		if readErr != nil {
			return readErr
		}
		var found bool
		origin, found, readErr = r.primaryStore.FindSessionExecutionOrigin(rCtx, reader, snapshot.Session, intent.WorkspaceID, intent.ExecutionID)
		if readErr != nil || !found || !origin.NotifyOnExit {
			return readErr
		}
		absorbed, readErr := r.primaryStore.IsExecutionNotifiedOrTerminal(rCtx, reader, snapshot.Session, origin.CommitIndex, origin.InstanceID, origin.ExecutionID)
		if readErr == nil && !absorbed {
			eligible = true
		}
		return readErr
	})
	return snapshot, origin, eligible, err
}

func ownerHasPendingWaitForExecution(calls []domain.PendingToolCall, workspaceID, executionID, terminalEventID string) bool {
	return slices.ContainsFunc(calls, func(call domain.PendingToolCall) bool {
		if call.ExecutionID == executionID && call.WorkspaceID == workspaceID {
			return true
		}
		if call.IsEventAwait() {
			meta, err := domain.ExtractAwaitMeta(call)
			if err == nil && slices.Contains(meta.EventIDs, terminalEventID) {
				return true
			}
		}
		return false
	})
}
