package eventbus

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/metric"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sweep"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	// DefaultRelayInterval is the fallback sweep cadence for unacknowledged primary completion intents.
	DefaultRelayInterval = 5 * time.Second
	// DefaultRelayBatchSize bounds how many pending intent metadata rows are fetched per keyset page.
	DefaultRelayBatchSize int32 = 128
	// DefaultRelayMaxIntentsPerSession bounds sequential intent application per single RelaySession call.
	DefaultRelayMaxIntentsPerSession = 64
	// DefaultRelayOpTimeout bounds each primary read, event-DB apply, or primary ack step.
	DefaultRelayOpTimeout = 10 * time.Second
)

var (
	errRelayNotConfigured = errors.New("eventbus: completion relay requires primary pool, store, and dynamic event bus")
	ErrCompletionAhead    = errors.New("eventbus: events completion watermark exceeds primary sequence")
)

// RelayConfig configures CompletionRelay sweep cadence, bounds, and observability.
type RelayConfig struct {
	SweepInterval        time.Duration
	ScanBatchSize        int32
	MaxPagesPerSweep     int
	MaxIntentsPerSession int
	SweepBudget          time.Duration
	OpTimeout            time.Duration
	Logger               *slog.Logger
	MeterProvider        metric.MeterProvider
	Now                  func() time.Time
}

// RelaySessionReport summarizes sequential intent application for one session.
type RelaySessionReport struct {
	Applied int
	Acked   int
	HitCap  bool
}

// RelaySweepReport summarizes one cross-tenant fallback sweep of unacknowledged completion intents.
type RelaySweepReport struct {
	sweep.Report
	SessionsRelayed int
	IntentsApplied  int
	IntentsAcked    int
	SessionErrors   int
}

// CompletionRelay delivers committed primary-DB session completion lifecycle intents
// (public.agent_session_completion_intents) sequentially to the dedicated events database
// without ever holding a primary session lock while waiting on the events database.
type CompletionRelay struct {
	loops        sweep.Group
	pass         *sweep.Pass[store.CompletionIntentCursor, store.PendingCompletionIntentRef]
	primaryPool  EventsTransactor
	primaryStore *store.Store
	bus          *AgentEventBus
	cfg          RelayConfig
	metrics      *relayMetrics
}

// NewCompletionRelay constructs a sequential completion lifecycle relay between primary PG and AgentEventBus.
func NewCompletionRelay(
	primaryPool EventsTransactor,
	primaryStore *store.Store,
	bus *AgentEventBus,
	cfg RelayConfig,
) *CompletionRelay {
	if primaryStore == nil {
		primaryStore = store.New()
	}
	cfg.Logger = eventLogger(cfg.Logger)
	cfg.SweepInterval = positiveOr(cfg.SweepInterval, DefaultRelayInterval)
	cfg.ScanBatchSize = positiveOr(cfg.ScanBatchSize, DefaultRelayBatchSize)
	cfg.MaxPagesPerSweep = positiveOr(cfg.MaxPagesPerSweep, DefaultMaxPagesPerSweep)
	cfg.MaxIntentsPerSession = positiveOr(cfg.MaxIntentsPerSession, DefaultRelayMaxIntentsPerSession)
	cfg.SweepBudget = positiveOr(cfg.SweepBudget, DefaultSweepBudget)
	cfg.OpTimeout = positiveOr(cfg.OpTimeout, DefaultRelayOpTimeout)
	r := &CompletionRelay{
		primaryPool:  primaryPool,
		primaryStore: primaryStore,
		bus:          bus,
		cfg:          cfg,
		metrics:      newRelayMetrics(cfg.MeterProvider),
	}
	r.pass = sweep.New(primaryPool, r.scanPendingPage)
	return r
}

// Start launches the bounded fallback sweep loop for unacknowledged primary completion intents.
func (r *CompletionRelay) Start(ctx context.Context) error {
	if !r.configured() {
		return errRelayNotConfigured
	}
	return r.loops.Start(ctx, sweep.Every(r.cfg.SweepInterval, r.cfg.Logger, r.SweepPendingIntents))
}

func (r *CompletionRelay) Stop(ctx context.Context) error {
	if r == nil {
		return nil
	}
	return r.loops.Stop(ctx)
}

// RelaySession reads the earliest unacknowledged completion intent for (tenantID, sessionID) in
// primary PG, releases the primary connection, applies the intent sequentially to the events DB,
// and acknowledges the exact (tenant_id, session_id, seq) row in primary PG.
func (r *CompletionRelay) RelaySession(
	ctx context.Context,
	tenantID uuid.UUID,
	sessionID public.SessionID,
) (RelaySessionReport, error) {
	if !r.configured() {
		return RelaySessionReport{}, errRelayNotConfigured
	}
	var report RelaySessionReport
	for range r.cfg.MaxIntentsPerSession {
		if ctx.Err() != nil {
			return report, ctx.Err()
		}

		// 1. Read earliest unacked intent from primary PG and release connection immediately.
		intent, found, err := r.readEarliestIntent(ctx, tenantID, sessionID)
		if err != nil {
			r.metrics.intents.add(ctx, "error", 1)
			return report, err
		}
		if !found {
			return report, nil
		}

		// 2. Apply strictly one intent to the dedicated events database.
		applied, err := r.applyIntent(ctx, intent)
		if err != nil {
			r.metrics.intents.add(ctx, "error", 1)
			return report, err
		}
		report.Applied++
		r.metrics.intents.add(ctx, "applied", 1)

		// 3. Acknowledge exact (tenant_id, session_id, seq) in primary PG.
		acked, err := r.ackIntent(ctx, intent, applied)
		if err != nil {
			r.metrics.intents.add(ctx, "error", 1)
			return report, err
		}
		if acked {
			report.Acked++
			r.metrics.intents.add(ctx, "acked", 1)
		}
	}

	// Check whether more intents remain after hitting the per-call bound.
	_, more, err := r.readEarliestIntent(ctx, tenantID, sessionID)
	report.HitCap = more
	return report, err
}

// DrainPending may inherit a partial periodic pass. Only a full pass without
// progress can prove that the remaining intents cannot currently be drained.
func (r *CompletionRelay) DrainPending(ctx context.Context) (RelaySweepReport, error) {
	var total RelaySweepReport
	startOfPass := -1
	for {
		rep, err := r.SweepPendingIntents(ctx)
		accumulateRelaySweep(&total, rep)
		if err != nil {
			return total, err
		}
		if rep.PausedAtCursor {
			continue
		}
		pending, err := r.hasPendingIntents(ctx)
		if err != nil || !pending {
			return total, err
		}
		if total.IntentsAcked == startOfPass {
			return total, errors.New("eventbus: completion relay drain made no progress while intents remain")
		}
		startOfPass = total.IntentsAcked
	}
}

func (r *CompletionRelay) SweepPendingIntents(ctx context.Context) (RelaySweepReport, error) {
	if !r.configured() {
		return RelaySweepReport{}, errRelayNotConfigured
	}
	var report RelaySweepReport
	stats, err := r.pass.Run(ctx, r.cfg.Now, r.cfg.MaxPagesPerSweep, r.cfg.SweepBudget, r.cfg.OpTimeout,
		func(c context.Context, _ time.Time, refs []store.PendingCompletionIntentRef, firstPage bool) *store.CompletionIntentCursor {
			seen := make(map[store.TurnKey]struct{}, len(refs))
			var last *store.CompletionIntentCursor
			for _, ref := range refs {
				if c.Err() != nil {
					break
				}
				r.relayUniqueIntentRef(c, ref, seen, &report)
				if !sweep.CanAdvance(c, firstPage && last == nil) {
					break
				}
				last = &store.CompletionIntentCursor{CreatedAt: ref.CreatedAt, TenantID: ref.TenantID, SessionID: ref.SessionID, Seq: ref.Seq}
			}
			return last
		})
	report.Report = stats
	r.metrics.sweeps.add(ctx, sweepOutcome(err, stats.Scanned, report.SessionErrors), 1)
	return report, err
}

func (r *CompletionRelay) configured() bool {
	return r != nil && r.primaryPool != nil && r.primaryStore != nil && r.bus.DynamicEnabled()
}

func (r *CompletionRelay) scanPendingPage(ctx context.Context, reader db.GlobalReader, cutoff time.Time, after *store.CompletionIntentCursor) ([]store.PendingCompletionIntentRef, *store.CompletionIntentCursor, error) {
	return r.primaryStore.ScanPendingCompletionIntents(ctx, reader, store.ScanPendingCompletionIntentsParams{Cutoff: cutoff, After: after, Limit: r.cfg.ScanBatchSize})
}

func accumulateRelaySweep(total *RelaySweepReport, rep RelaySweepReport) {
	total.Pages += rep.Pages
	total.Scanned += rep.Scanned
	total.SessionsRelayed += rep.SessionsRelayed
	total.IntentsApplied += rep.IntentsApplied
	total.IntentsAcked += rep.IntentsAcked
	total.SessionErrors += rep.SessionErrors
}

func (r *CompletionRelay) hasPendingIntents(ctx context.Context) (bool, error) {
	checkCtx, cancel := context.WithTimeout(ctx, r.cfg.OpTimeout)
	defer cancel()
	var hasPending bool
	err := r.primaryPool.WithinSystemRead(checkCtx, func(sysCtx context.Context, reader db.GlobalReader) error {
		var checkErr error
		hasPending, checkErr = r.primaryStore.HasPendingCompletionIntents(sysCtx, reader)
		return checkErr
	})
	return hasPending, err
}

func (r *CompletionRelay) relayUniqueIntentRef(
	ctx context.Context,
	ref store.PendingCompletionIntentRef,
	seen map[store.TurnKey]struct{},
	report *RelaySweepReport,
) {
	key := store.TurnKey{TenantID: ref.TenantID, SessionID: ref.SessionID}
	if _, dup := seen[key]; dup {
		return
	}
	seen[key] = struct{}{}
	sRep, sErr := r.RelaySession(ctx, ref.TenantID, ref.SessionID)
	report.SessionsRelayed++
	report.IntentsApplied += sRep.Applied
	report.IntentsAcked += sRep.Acked
	if sErr != nil {
		report.SessionErrors++
		r.cfg.Logger.WarnContext(ctx, "eventbus completion relay session failed",
			slog.String("tenant_id", ref.TenantID.String()),
			slog.String("session_id", ref.SessionID.String()),
			slog.Any("error", sErr),
		)
	}
}

func (r *CompletionRelay) readEarliestIntent(
	ctx context.Context,
	tenantID uuid.UUID,
	sessionID public.SessionID,
) (domain.CompletionIntent, bool, error) {
	readCtx, cancel := context.WithTimeout(ctx, r.cfg.OpTimeout)
	defer cancel()
	return readOne(readCtx, r.primaryPool, tenantID, func(c context.Context, reader db.Reader) (domain.CompletionIntent, bool, error) {
		return r.primaryStore.GetEarliestCompletionIntent(c, reader, tenantID, sessionID)
	})
}

func (r *CompletionRelay) applyIntent(ctx context.Context, intent domain.CompletionIntent) (int64, error) {
	opCtx, cancel := context.WithTimeout(ctx, r.cfg.OpTimeout)
	defer cancel()
	switch intent.Operation {
	case domain.CompletionOpReset:
		res, err := r.bus.ResetCompletion(opCtx, ResetCompletionRequest{
			TenantID:  intent.TenantID,
			SessionID: intent.SessionID,
			Seq:       intent.Seq,
		})
		return res.AppliedSeq, err
	case domain.CompletionOpComplete:
		res, err := r.bus.OccurCompletion(opCtx, OccurCompletionRequest{
			TenantID:      intent.TenantID,
			SessionID:     intent.SessionID,
			Seq:           intent.Seq,
			SourceEventID: intent.SourceEventID,
			Payload:       intent.ImmutableResult,
		})
		return res.AppliedSeq, err
	default:
		return 0, errors.New("eventbus: unsupported completion intent operation")
	}
}

func (r *CompletionRelay) ackIntent(ctx context.Context, intent domain.CompletionIntent, applied int64) (bool, error) {
	ackCtx, cancel := context.WithTimeout(ctx, r.cfg.OpTimeout)
	defer cancel()
	acked, err := tenantWrite(ackCtx, r.primaryPool, intent.TenantID, func(txCtx context.Context, tx db.Tx) (bool, error) {
		// A newer watermark can be a concurrent relay or a primary-only restore.
		// Re-read the primary after the event transaction has closed.
		if applied > intent.Seq {
			session, readErr := r.primaryStore.GetSession(txCtx, tx, intent.TenantID, intent.SessionID)
			if readErr != nil {
				return false, readErr
			}
			if applied > session.CompletionSeq {
				return false, fmt.Errorf("%w: applied=%d primary=%d", ErrCompletionAhead, applied, session.CompletionSeq)
			}
		}
		return r.primaryStore.AckCompletionIntent(txCtx, tx, intent.TenantID, intent.SessionID, intent.Seq)
	})
	if errors.Is(err, ErrCompletionAhead) {
		r.metrics.intents.add(ctx, "watermark_ahead", 1)
		r.cfg.Logger.ErrorContext(ctx, "completion relay refused to acknowledge a divergent watermark", slog.String("tenant_id", intent.TenantID.String()), slog.String("session_id", intent.SessionID.String()), slog.Any("error", err))
	}
	return acked, err
}
