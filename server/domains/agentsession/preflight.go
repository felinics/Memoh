package agentsession

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/eventbus"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const preflightPageSize = 128

var errNotAwaitOwner = errors.New("agentsession: single DSN lacks unrestricted owner visibility")

type ownerAwaitReader struct{ pool *db.Pool }

type expectedListener struct {
	key                    store.ExpectedEventListenerKey
	revertClock, turnClock int64
}

// DrainAgentEventsReport summarizes a zero-producer completion intent drain and disable-safety check.
type DrainAgentEventsReport struct {
	IntentsApplied     int
	IntentsAcked       int
	RemainingIntents   int64
	RemainingListeners int64
	// The relay returns both counters together. Each remaining count is
	// authoritative only after its own read transaction succeeds.
	RelayCounted     bool
	IntentsCounted   bool
	ListenersCounted bool
}

// AgentEventsMaintenance operates on the worker pools supplied at bootstrap.
// It never starts producers, owns connections or exposes transactions to callers.
type AgentEventsMaintenance struct {
	primary, events *db.Pool
	// OnPreflightStage receives fixed stage names, never tenant or event data.
	OnPreflightStage func(string)
}

func readSystem[T any](ctx context.Context, pool db.SystemReadRunner, read func(context.Context, db.GlobalReader) (T, error)) (T, error) {
	var result T
	err := pool.WithinSystemRead(ctx, func(rCtx context.Context, r db.GlobalReader) error {
		var readErr error
		result, readErr = read(rCtx, r)
		return readErr
	})
	return result, err
}

// Release the source transaction before each visit: a visit may read the other database.
func visitPages[T, K any](ctx context.Context, pool db.SystemReadRunner,
	scan func(context.Context, db.GlobalReader, *K, int32) ([]T, *K, error), visit func([]T) error,
) error {
	var cursor *K
	for {
		page, err := readSystem(ctx, pool, func(rCtx context.Context, r db.GlobalReader) ([]T, error) {
			rows, next, scanErr := scan(rCtx, r, cursor, preflightPageSize)
			cursor = next
			return rows, scanErr
		})
		if err != nil {
			return err
		}
		if len(page) != 0 {
			if err := visit(page); err != nil {
				return err
			}
		}
		if cursor == nil {
			return nil
		}
	}
}

// The disabled path has only a primary pool. Verification and drain
// must establish visibility in both databases before reading any state.
func verifySystemReads(ctx context.Context, primary, events *db.Pool) error {
	const intents = "public.agent_session_completion_intents"
	if err := primary.VerifySystemReadRole(ctx, "public.agent_sessions", intents); err != nil {
		return err
	}
	for _, column := range []string{"immutable_result", "source_event_id"} {
		if err := primary.VerifyColumnPrivilege(ctx, "role_system_ro", intents, column, "SELECT", false); err != nil {
			return fmt.Errorf("agentsession: primary completion intent column isolation: %w", err)
		}
	}
	if events != nil {
		return events.VerifySystemReadRole(ctx, "public.pending_events")
	}
	return nil
}

// NewAgentEventsMaintenance uses the configured databases. Only the disable check permits a nil events pool.
func NewAgentEventsMaintenance(primary, events *db.Pool) AgentEventsMaintenance {
	return AgentEventsMaintenance{primary: primary, events: events}
}

// VerifyWatermarks checks both directions without overlapping transactions.
func (m AgentEventsMaintenance) VerifyWatermarks(ctx context.Context) error {
	primary, events := m.primary, m.events
	if primary == nil || events == nil {
		return errors.New("agentsession: primary and events database pools are required")
	}
	m.stage("system_reads")
	if err := verifySystemReads(ctx, primary, events); err != nil {
		return err
	}
	st, ev := store.New(), store.NewEventStore()
	m.stage("parked_listeners")
	if err := checkParkedWaits(ctx, primary, primary, st, events); err != nil {
		return err
	}
	m.stage("acknowledged_watermarks")
	if err := visitPages(ctx, primary, st.ScanAckedCompletionWatermarks, func(page []store.AckedCompletionWatermark) error {
		return verifyAckedPage(ctx, events, ev, page)
	}); err != nil {
		return fmt.Errorf("agentsession: verify acknowledged completion watermarks: %w", err)
	}
	// Re-read the primary *after* observing each applied sequence. This catches even
	// sessions absent from the first pass without rejecting concurrent relay progress.
	m.stage("applied_watermarks")
	if err := visitPages(ctx, events, ev.ScanAppliedCompletionWatermarks, func(page []store.AppliedCompletionWatermark) error {
		return primary.WithinSystemRead(ctx, func(rCtx context.Context, r db.GlobalReader) error {
			return st.CheckAppliedCompletionWatermarks(rCtx, r, page)
		})
	}); err != nil {
		return fmt.Errorf("agentsession: verify applied completion watermarks: %w", err)
	}
	return nil
}

func verifyAckedPage(ctx context.Context, events *db.Pool, ev *store.EventStore, page []store.AckedCompletionWatermark) error {
	tenants := make([]uuid.UUID, len(page))
	ids := make([]string, len(page))
	for i, row := range page {
		id, err := eventbuspub.SessionCompleted(row.SessionID)
		if err != nil {
			return err
		}
		tenants[i], ids[i] = row.TenantID, id.String()
	}
	return events.WithinSystemRead(ctx, func(rCtx context.Context, r db.GlobalReader) error {
		applied, err := ev.ListCompletionWatermarksByTargets(rCtx, r, tenants, ids)
		if err != nil {
			return err
		}
		for i, row := range page {
			seq := applied[store.EventKey{TenantID: row.TenantID, EventID: ids[i]}]
			if seq < row.MinAckedSeq {
				return fmt.Errorf("events database is missing or behind primary acknowledged completion watermarks: tenant=%s session=%s expected>=%d got=%d",
					row.TenantID, row.SessionID, row.MinAckedSeq, seq)
			}
		}
		return nil
	})
}

// Only the tenant-scoped read may load the pending snapshot. Visit its targets
// after closing the transaction so the caller can flush a full listener batch.
func visitDynamicWaits(ctx context.Context, primary *db.Pool, st *store.Store, ref store.SessionRef, parkedOnly bool, visit func(expectedListener) error) error {
	var calls []domain.PendingToolCall
	var revert, turn int64
	err := primary.WithinTenantRead(ctx, ref.TenantID, func(rCtx context.Context, r db.Reader) error {
		sess, err := st.GetSession(rCtx, r, ref.TenantID, ref.SessionID)
		if err != nil {
			if turncontrol.MissingSession(err) {
				return nil
			}
			return err
		}
		if parkedOnly && (sess.TurnOpen || sess.NextAwaitTimeoutAt == nil) {
			return nil
		}
		state, err := turncontrol.StateAtHead(rCtx, st, r, sess)
		if err != nil {
			return err
		}
		revert, turn = sess.RevertClock, sess.TurnClock
		calls = state.AtSafePoint().PendingCalls
		return nil
	})
	if err != nil {
		return fmt.Errorf("agentsession: inspect session %s for active dynamic waits: %w", ref.SessionID, err)
	}
	for _, call := range calls {
		if !call.IsAwaitCall() {
			continue
		}
		meta, err := domain.ExtractAwaitMeta(call)
		if err != nil {
			return fmt.Errorf("unreadable await_event metadata on wait %s: %w", call.InstanceID, err)
		}
		for _, id := range meta.EventIDs {
			key := store.ExpectedEventListenerKey{TenantID: ref.TenantID, ListenerSessionID: ref.SessionID, InstanceID: call.InstanceID, EventID: id}
			if err := visit(expectedListener{key: key, revertClock: revert, turnClock: turn}); err != nil {
				return err
			}
		}
	}
	return nil
}

// Without an events pool we are checking disable safety: even a wait that
// reopened after the page scan must prevent shutdown.
func checkParkedWaits(ctx context.Context, primary *db.Pool, reader db.SystemReadRunner, st *store.Store, events *db.Pool) error {
	ev := store.NewEventStore()
	batch := make([]expectedListener, 0, preflightPageSize)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		keys := make([]store.ExpectedEventListenerKey, len(batch))
		for i, item := range batch {
			keys[i] = item.key
		}
		existing, err := readSystem(ctx, events, func(rCtx context.Context, r db.GlobalReader) (map[store.ExpectedEventListenerKey]struct{}, error) {
			return ev.ListExistingEventListenersByTargets(rCtx, r, keys)
		})
		if err != nil {
			return err
		}
		missing := slices.DeleteFunc(batch, func(item expectedListener) bool {
			_, ok := existing[item.key]
			return ok
		})
		batch = batch[:0]
		return recheckMissingListeners(ctx, primary, st, missing)
	}
	collect := func(item expectedListener) error {
		if events == nil {
			return rejectDynamicWait(item)
		}
		batch = append(batch, item)
		if len(batch) == preflightPageSize {
			return flush()
		}
		return nil
	}
	return visitPages(ctx, reader, st.ScanParkedAwaitSessions, func(page []store.OverdueAwaitSession) error {
		for _, row := range page {
			ref := store.SessionRef{TenantID: row.TenantID, SessionID: row.SessionID}
			if err := visitDynamicWaits(ctx, primary, st, ref, events != nil, collect); err != nil {
				return err
			}
		}
		return flush()
	})
}

// Settlement during a rolling restart can remove a listener after the first primary read.
func recheckMissingListeners(ctx context.Context, primary *db.Pool, st *store.Store, missing []expectedListener) error {
	var last store.SessionRef
	for _, item := range missing {
		ref := store.SessionRef{TenantID: item.key.TenantID, SessionID: item.key.ListenerSessionID}
		if ref == last {
			continue
		}
		last = ref
		if err := visitDynamicWaits(ctx, primary, st, ref, true, func(now expectedListener) error {
			if slices.Contains(missing, now) {
				return fmt.Errorf("agentsession: events database is missing an expected listener for session=%s instance=%s event=%s",
					ref.SessionID, now.key.InstanceID, now.key.EventID)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// VerifySafeToDisable fails on the first pending intent or dynamic wait,
// including waits in an open turn that have not yet registered any listeners.
func (m AgentEventsMaintenance) VerifySafeToDisable(ctx context.Context) error {
	primary := m.primary
	if primary == nil {
		return errors.New("agentsession: primary database pool is required to verify agent_events disable safety")
	}
	m.stage("disable_system_reads")
	if err := verifySystemReads(ctx, primary, nil); err != nil {
		return err
	}
	return m.checkPrimaryDrained(ctx, primary)
}

// VerifySingleDSN checks disable safety and reports whether the embedded
// worker should use the table owner for overdue timer scans.
func (m AgentEventsMaintenance) VerifySingleDSN(ctx context.Context) (bool, error) {
	if m.primary == nil || m.events != nil {
		return false, errors.New("agentsession: single DSN requires only the primary pool")
	}
	err := m.checkPrimaryDrained(ctx, ownerAwaitReader{pool: m.primary})
	if errors.Is(err, errNotAwaitOwner) {
		return false, m.VerifySafeToDisable(ctx)
	}
	return err == nil, err
}

func (o ownerAwaitReader) WithinSystemRead(ctx context.Context, fn func(context.Context, db.GlobalReader) error) error {
	return o.pool.WithinGlobalRead(ctx, nil, func(c context.Context, r db.GlobalReader) error {
		allowed, err := store.New().CanReadAwaitsAsOwner(c, r)
		if err != nil {
			return err
		}
		if !allowed {
			return errNotAwaitOwner
		}
		return fn(c, r)
	})
}

func rejectDynamicWait(item expectedListener) error {
	return fmt.Errorf("agentsession: session %s still has active dynamic await_event wait %s; enable agent_events with accept_new_dynamic_waits=false to drain before disabling",
		item.key.ListenerSessionID, item.key.InstanceID)
}

// Drain runs a zero-producer completion intent drain against primary and events pools
// (never starting Runner, River workers, DeliveryWorker, or AwaitTimeoutScanner) and then verifies
// that both databases hold zero unacknowledged completion intents, zero active dynamic awaits,
// and zero remaining listeners, including those for events that have not occurred.
//
// All database operations strictly obey ctx without extending past the caller's deadline or cancel.
func (m AgentEventsMaintenance) Drain(ctx context.Context) (DrainAgentEventsReport, error) {
	primaryPool, eventsPool := m.primary, m.events
	if primaryPool == nil || eventsPool == nil {
		return DrainAgentEventsReport{}, errors.New("agentsession: primary and events database pools are required to drain agent_events")
	}
	if err := verifySystemReads(ctx, primaryPool, eventsPool); err != nil {
		return DrainAgentEventsReport{}, err
	}
	st := store.New().WithCompletionIntentsEnabled(true)
	evStore := store.NewEventStore()
	bus := eventbus.New(eventsPool, evStore, nil, eventbus.Config{})
	relay := eventbus.NewCompletionRelay(primaryPool, st, bus, eventbus.RelayConfig{})

	sweepRep, drainErr := relay.DrainPending(ctx)
	report := DrainAgentEventsReport{
		IntentsApplied: sweepRep.IntentsApplied,
		IntentsAcked:   sweepRep.IntentsAcked,
		RelayCounted:   true,
	}
	if ctx.Err() != nil {
		if drainErr == nil {
			drainErr = ctx.Err()
		}
		return report, fmt.Errorf("agentsession: completion intent drain aborted before verification: %w", drainErr)
	}

	countErr := m.remainingCounts(ctx, st, evStore, &report)
	if drainErr != nil {
		drainErr = fmt.Errorf("agentsession: completion intent drain incomplete: %w", drainErr)
		return report, errors.Join(drainErr, countErr)
	}
	if countErr != nil {
		return report, countErr
	}
	return m.verifyDrainCleanState(ctx, report)
}

func (m AgentEventsMaintenance) stage(name string) {
	if m.OnPreflightStage != nil {
		m.OnPreflightStage(name)
	}
}

func (m AgentEventsMaintenance) checkPrimaryDrained(ctx context.Context, reader db.SystemReadRunner) error {
	st := store.New()
	m.stage("pending_intents")
	pending, err := readSystem(ctx, reader, st.HasPendingCompletionIntents)
	if err != nil {
		return fmt.Errorf("agentsession: verify pending completion intents before disabling agent_events: %w", err)
	}
	if pending {
		return errors.New("agentsession: primary database still has unacknowledged completion relay intents; stop old worker producers and run drain-agent-events before restarting with agent_events.enabled=false")
	}
	m.stage("parked_waits")
	if err := checkParkedWaits(ctx, m.primary, reader, st, nil); err != nil {
		return err
	}
	m.stage("open_waits")
	return visitPages(ctx, reader, st.ScanOpenTurnSessions, func(page []store.SessionRef) error {
		for _, ref := range page {
			if err := visitDynamicWaits(ctx, m.primary, st, ref, false, rejectDynamicWait); err != nil {
				return err
			}
		}
		return nil
	})
}

func (m AgentEventsMaintenance) remainingCounts(ctx context.Context, st *store.Store, ev *store.EventStore, report *DrainAgentEventsReport) error {
	intents, primaryErr := readSystem(ctx, m.primary, st.CountPendingCompletionIntents)
	if primaryErr != nil {
		primaryErr = fmt.Errorf("count remaining completion intents: %w", primaryErr)
	} else {
		report.RemainingIntents, report.IntentsCounted = intents, true
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(primaryErr, err)
	}
	listeners, eventsErr := readSystem(ctx, m.events, ev.CountPendingEventListeners)
	if eventsErr != nil {
		eventsErr = fmt.Errorf("count remaining pending event listeners: %w", eventsErr)
	} else {
		report.RemainingListeners, report.ListenersCounted = listeners, true
	}
	return errors.Join(primaryErr, eventsErr, ctx.Err())
}

func (m AgentEventsMaintenance) verifyDrainCleanState(ctx context.Context, report DrainAgentEventsReport) (DrainAgentEventsReport, error) {
	if err := m.checkPrimaryDrained(ctx, m.primary); err != nil {
		return report, fmt.Errorf(
			"agentsession: primary database is not safe to disable agent_events (remaining_intents=%d, remaining_listeners=%d): %w",
			report.RemainingIntents, report.RemainingListeners, err,
		)
	}
	if report.RemainingListeners > 0 {
		return report, fmt.Errorf(
			"agentsession: events database still has unsettled listeners (remaining_listeners=%d); keep agent_events.enabled=true with accept_new_dynamic_waits=false until listeners drain to 0",
			report.RemainingListeners,
		)
	}
	return report, nil
}
