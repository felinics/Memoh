package eventbus

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// CompletionWatermarks tells, by event ID, which completion of a watched session can satisfy a wait.
type CompletionWatermarks struct {
	// MinSeq is the sequence that the events database must have reached.
	MinSeq map[string]int64
	// AfterSeq excludes completions that are older than queued work. Only a later one counts.
	AfterSeq map[string]int64
	// Lagging holds the sessions with an unpublished completion change. They have no watermark yet.
	Lagging map[string]public.SessionID
	// Blocked holds targets whose next result may precede already admitted work.
	// Recheck admission before registering a listener that would freeze that result.
	Blocked map[string]bool
}

type completionTarget struct {
	eventID   string
	sessionID public.SessionID
}

// Ready reports whether every target has a safe registration cutoff.
func (m *CompletionWatermarks) Ready() bool {
	return len(m.Lagging) == 0 && len(m.Blocked) == 0
}

// Deferred returns targets whose current completion cannot satisfy a new hit or prove a timeout.
func (m *CompletionWatermarks) Deferred() map[string]bool {
	if m.Ready() {
		return nil
	}
	out := make(map[string]bool, len(m.Blocked)+len(m.Lagging))
	for id := range m.Blocked {
		out[id] = true
	}
	for id := range m.Lagging {
		out[id] = true
	}
	return out
}

func (m *CompletionWatermarks) block(id string) {
	if m.Blocked == nil {
		m.Blocked = make(map[string]bool)
	}
	m.Blocked[id] = true
}

// InspectCompletionQueues reads the control queue of every session whose completion eventIDs names.
// Call it before reading the watermarks. A control leaves its queue only after it is recorded or
// dropped, so one that moves between the two reads is never missed.
func InspectCompletionQueues(ctx context.Context, turns *store.TurnStore, tenantID uuid.UUID, eventIDs []string) (map[string]store.TurnSnapshot, error) {
	queues := make(map[string]store.TurnSnapshot)
	for _, target := range completionTargets(eventIDs) {
		snapshot, err := turns.Inspect(ctx, store.TurnKey{TenantID: tenantID, SessionID: target.sessionID})
		if err != nil {
			return nil, err
		}
		queues[target.eventID] = snapshot
	}
	return queues, nil
}

// LoadCompletionMinSeq checks existing subscriptions without applying a new queue cutoff.
func LoadCompletionMinSeq(ctx context.Context, pool db.TenantTransactor, st *store.Store, tenantID uuid.UUID, eventIDs []string) (map[string]int64, error) {
	if pool == nil || st == nil {
		return map[string]int64{}, nil
	}
	marks, err := LoadCompletionWatermarks(ctx, pool, st, tenantID, eventIDs, nil)
	return marks.MinSeq, err
}

// LoadCompletionWatermarks reads the watermarks and publishes any owed completion. If a session lags,
// it returns store.ErrProjectionBehind and the caller must read the queues and watermarks again.
func LoadCompletionWatermarks(
	ctx context.Context,
	pool db.TenantTransactor,
	st *store.Store,
	tenantID uuid.UUID,
	eventIDs []string,
	queues map[string]store.TurnSnapshot,
) (CompletionWatermarks, error) {
	marks, err := ReadCompletionWatermarks(ctx, pool, st, tenantID, eventIDs, queues)
	if err != nil {
		return CompletionWatermarks{}, err
	}
	return marks, ReconcileCompletionWatermarks(ctx, pool, st, tenantID, marks)
}

// ReadCompletionWatermarks reads the watermarks of every session whose completion eventIDs names, and
// reports lagging sessions without an error. It takes no row lock and releases the primary reader
// before callers enter the events database. queues holds the work that may not be in history yet. Pass
// nil to check a wait that already has its listeners.
func ReadCompletionWatermarks(
	ctx context.Context,
	pool db.TenantTransactor,
	st *store.Store,
	tenantID uuid.UUID,
	eventIDs []string,
	queues map[string]store.TurnSnapshot,
) (CompletionWatermarks, error) {
	targets := completionTargets(eventIDs)
	if len(targets) == 0 {
		return CompletionWatermarks{}, nil
	}
	var marks CompletionWatermarks
	err := db.WithinTenantReadOpts(ctx, pool, tenantID, &db.TxOptions{IsoLevel: db.IsoRepeatableRead}, func(ctx context.Context, r db.Reader) error {
		marks = CompletionWatermarks{MinSeq: make(map[string]int64), AfterSeq: make(map[string]int64), Lagging: make(map[string]public.SessionID)}
		for _, target := range targets {
			baseline, readErr := st.GetSessionBaseline(ctx, r, tenantID, target.sessionID)
			if readErr != nil {
				return readErr
			}
			// A later deferred answer never masks an earlier committed
			// result that still needs to reach an existing listener.
			if baseline.CompletionSeq > 0 {
				marks.MinSeq[target.eventID] = baseline.CompletionSeq
			}
			if baseline.CompletionResetPending {
				// An open turn can owe either a reset or a deferred answer.
				// The locked projection alone decides which can be published.
				marks.Lagging[target.eventID] = target.sessionID
				if queues != nil && baseline.TurnOpen {
					marks.block(target.eventID)
				}
				continue
			}
			queued, blocked, err := queuedStarters(ctx, r, st, tenantID, target.sessionID, baseline, queues[target.eventID])
			if err != nil {
				return err
			}
			if blocked {
				marks.block(target.eventID)
			}
			// A blocked starter can be withdrawn before the next poll.
			// Remember the answer it excluded even before registration.
			if queued && baseline.CompletionSeq > 0 {
				marks.AfterSeq[target.eventID] = baseline.CompletionSeq
			}
		}
		return nil
	})
	if err != nil {
		return CompletionWatermarks{}, err
	}
	return marks, nil
}

// ReconcileCompletionWatermarks publishes the completions that lagging sessions owe. It can wait for
// their row locks.
//
// CompletionResetPending marks a completion change that has not been published. Either an open turn
// has its answer and will publish it on close, or the change was written without publishing, as when
// the events database is disabled. Only the second kind can be published here. Both return
// store.ErrProjectionBehind, because these sessions still have no watermark. Each session commits
// separately: one whose turn is still open must not roll back another's completion.
func ReconcileCompletionWatermarks(ctx context.Context, pool db.TenantTransactor, st *store.Store, tenantID uuid.UUID, marks CompletionWatermarks) error {
	if marks.Ready() {
		return nil
	}
	sessions := slices.SortedFunc(maps.Values(marks.Lagging), func(a, b public.SessionID) int { return cmp.Compare(a.String(), b.String()) })
	var failed error
	for i, id := range sessions {
		if ctx.Err() != nil {
			failed = cmp.Or(failed, ctx.Err())
			break
		}
		// A locked row must leave part of this attempt for every later session.
		attempt := ctx
		cancel := func() {}
		if deadline, ok := ctx.Deadline(); ok && i+1 < len(sessions) {
			attempt, cancel = context.WithTimeout(ctx, time.Until(deadline)/time.Duration(len(sessions)-i))
		}
		err := pool.WithinTenantTx(attempt, tenantID, nil, func(ctx context.Context, tx db.Tx) error {
			_, _, err := st.ReconcilePendingCompletionReset(ctx, tx, tenantID, id, time.Time{})
			return err
		})
		timedOut := errors.Is(attempt.Err(), context.DeadlineExceeded) && ctx.Err() == nil
		cancel()
		if err != nil && !timedOut && !errors.Is(err, store.ErrProjectionBehind) {
			failed = cmp.Or(failed, err)
		}
	}
	return cmp.Or(failed, store.ErrProjectionBehind)
}

// Only a single unrecorded turn starter at the queue head with no active owner
// may bind a listener before entering history. A closed turn still rejects
// stale owners, non-head cancellations, and system starters behind a parked
// await, whose stop completion must not satisfy the wait. Behind an open turn,
// only an ownerless follow-up or a command that already opened the turn may
// bind early.
func queuedStarters(
	ctx context.Context, r db.Reader, st *store.Store, tenantID uuid.UUID,
	sessionID public.SessionID, baseline store.SessionBaseline, queue store.TurnSnapshot,
) (bool, bool, error) {
	var sources []string
	for _, c := range queue.Pending {
		if source, ok := turncontrol.TurnStarterSource(c, baseline.RevertClock); ok {
			sources = append(sources, source)
		}
	}
	if len(sources) == 0 {
		return false, false, nil
	}
	recorded, err := st.RecordedControlSources(ctx, r, tenantID, sessionID, sources)
	if err != nil {
		return false, false, err
	}
	pending := slices.DeleteFunc(sources, func(id string) bool { return recorded[id] })
	switch len(pending) {
	case 0:
		return false, false, nil
	case 1:
	default:
		return true, true, nil
	}
	head := queue.Pending[0]
	source, starter := turncontrol.TurnStarterSource(head, baseline.RevertClock)
	if !starter || source != pending[0] || queue.MessageID != "" {
		return true, true, nil
	}
	if !baseline.TurnOpen {
		blocked, checkErr := closedTurnStarterBlocked(ctx, r, st, tenantID, sessionID, baseline, queue, head)
		if checkErr != nil {
			return false, false, checkErr
		}
		return true, blocked, nil
	}
	return true, openTurnStarterBlocked(baseline, queue, head), nil
}

func openTurnStarterBlocked(baseline store.SessionBaseline, queue store.TurnSnapshot, head store.TurnControl) bool {
	if queue.Cancel != nil {
		return true
	}
	in, _, _ := turncontrol.DecodeTurnControl(head)
	sameTurn := in.IsFollowUp() || in.Command != nil && head.ExpectedTurnClock < baseline.TurnClock
	return !sameTurn
}

func closedTurnStarterBlocked(
	ctx context.Context, r db.Reader, st *store.Store, tenantID uuid.UUID,
	sessionID public.SessionID, baseline store.SessionBaseline, queue store.TurnSnapshot, head store.TurnControl,
) (bool, error) {
	if queue.Cancel != nil && !turncontrol.CancelTargetsQueuedHead(queue.Cancel, queue.Pending) {
		return true, nil
	}
	if !baseline.Exists || head.Scope != store.ScopeSystem {
		return false, nil
	}
	state, err := st.GetStateAt(ctx, r, store.GetStateAtParams{TenantID: tenantID, SessionID: sessionID})
	if err != nil {
		return false, err
	}
	return turncontrol.HasParkedAwait(state), nil
}

func completionTargets(eventIDs []string) []completionTarget {
	var targets []completionTarget
	seen := make(map[string]bool)
	for _, raw := range eventIDs {
		ev, err := eventbuspub.ParseDynamicEventID(raw)
		if err != nil || !ev.IsCompletion() || seen[raw] {
			continue
		}
		if sid, ok := ev.SessionID(); ok {
			seen[raw] = true
			targets = append(targets, completionTarget{eventID: raw, sessionID: sid})
		}
	}
	return targets
}
