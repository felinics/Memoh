package sessionoperator

import (
	"context"
	"errors"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

func turnEvents(session domain.Session) op.TurnEvents {
	address := func(clock int64) string {
		id, err := eventbuspub.TurnStopped(session.ID, eventbuspub.Turn{
			Generation: session.CreatedAt.UnixMicro(), RevertClock: session.RevertClock, TurnClock: clock,
		})
		if err != nil {
			return ""
		}
		return id.String()
	}
	done, _ := eventbuspub.SessionCompleted(session.ID)
	result := op.TurnEvents{Completion: done.String(), Next: address(session.TurnClock + 1)}
	last := session.TurnClock
	if session.TurnOpen {
		result.Current = address(last)
		last--
		if session.SystemOriginTurnClock != nil {
			last = *session.SystemOriginTurnClock
		}
	}
	result.Last = address(last)
	return result
}

// Last is only a candidate until verified: takeover may skip a clock,
// and reverting does not reset turn_clock.
func (o *observer) discoverStops(ctx context.Context, state *op.Observation) error {
	if !o.svc.events.AcceptsNewDynamicWaits() {
		state.TurnEvents = op.TurnEvents{}
		return nil
	}
	if state.TurnEvents.Last == "" {
		return nil
	}
	id, err := eventbuspub.ParseDynamicEventID(state.TurnEvents.Last)
	if err != nil {
		return err
	}
	stop, err := o.svc.events.InspectTurnStop(ctx, o.svc.pool, o.svc.store, o.tenant, id)
	if err != nil {
		return err
	}
	if stop.Event.OccurredAt == nil {
		state.TurnEvents.Last = ""
	}
	return nil
}

// Session-scoped lifecycle IDs need no --agent. Resolve the anchor against
// the authenticated member before using the managed per-kind authorizer.
// A terminal or an ask always needs an explicit owning conversation.
func (o *observer) eventAnchor(ctx context.Context, conversation string, events []eventbuspub.DynamicEventID) (public.SessionID, error) {
	if len(events) == 0 {
		return public.SessionID{}, nil
	}
	var sid public.SessionID
	if conversation != "" {
		var err error
		sid, err = turncontrol.SessionID(o.tenant, o.actor, conversation)
		if err != nil {
			return public.SessionID{}, err
		}
	} else {
		sid, _ = events[0].SessionID()
	}
	for _, ev := range events {
		if conversation == "" && !ev.IsCompletion() && ev.Kind() != eventbuspub.KindTurnStopped {
			return public.SessionID{}, turncontrol.Invalid("conversation_id", apperr.ViolationRequired, "conversation required for this event")
		}
	}
	err := db.SingleTenantRead(ctx, o.svc.pool, o.tenant, func(c context.Context, r db.Reader) error {
		owner, conv, err := o.svc.store.ManagedAskOwner(c, r, domain.Session{TenantID: o.tenant, ID: sid})
		if err != nil {
			return err
		}
		expected, err := turncontrol.SessionID(o.tenant, o.actor, conv.String())
		if err != nil || owner != o.actor || expected != sid {
			return store.ErrTurnConflict
		}
		return nil
	})
	return sid, err
}

// AwaitEvent polls without creating durable listeners or injecting controls.
// The short RPC budget allows credential checks on every continuation.
func (o *observer) AwaitEvent(ctx context.Context, conversation string, events []string, timeout *int64) (op.EventPoll, error) {
	seconds, parsed, ids, err := parseManagedEventAwaitArgs(op.ManagedRequest{Events: events, Timeout: timeout})
	if err != nil {
		return op.EventPoll{}, err
	}
	ctx, cancel := o.svc.observationContext(ctx)
	defer cancel()
	anchor, err := o.eventAnchor(ctx, conversation, parsed)
	if errors.Is(err, store.ErrTurnConflict) {
		return op.EventPoll{Status: "not_found"}, nil
	}
	if err != nil {
		return op.EventPoll{}, err
	}
	if err = o.svc.authorizeManagedEventAwait(ctx, o.tenant, anchor, parsed); err != nil {
		return op.EventPoll{}, err
	}
	return o.waitForEvent(ctx, anchor, parsed, ids, seconds)
}

func (o *observer) waitForEvent(ctx context.Context, anchor public.SessionID, parsed []eventbuspub.DynamicEventID, ids []string, seconds int64) (op.EventPoll, error) {
	const maxPoll = 5
	budget := int64(maxPoll)
	status := "pending"
	if seconds > 0 && seconds <= maxPoll {
		budget, status = seconds, "timeout"
	}
	wait := managedAwait{
		key: store.TurnKey{TenantID: o.tenant, SessionID: anchor},
		waitKey: domain.EventWaitKey{
			TenantID: o.tenant, SessionID: anchor, InstanceID: "cli_poll_" + uuid.NewV7().String(),
		},
		eventIDs: ids, busIDs: nonTurnIDs(parsed), parsedEvents: parsed,
	}
	timer := time.NewTimer(time.Duration(budget) * time.Second)
	defer timer.Stop()
	poll := time.NewTicker(time.Second)
	defer poll.Stop()
	final := false
	for {
		result, err := o.pollEvents(ctx, &wait)
		if err != nil || result.Status != "" {
			return result, err
		}
		if final {
			return op.EventPoll{Status: status}, nil
		}
		select {
		case <-ctx.Done():
			return op.EventPoll{}, ctx.Err()
		case <-timer.C:
			final = true
		case <-poll.C:
		}
	}
}

func (o *observer) pollEvents(ctx context.Context, wait *managedAwait) (op.EventPoll, error) {
	if len(wait.eventIDs) == 0 {
		return op.EventPoll{}, nil
	}
	stop, err := o.svc.inspectStops(ctx, o.tenant, wait.parsedEvents, wait.eventIDs, "")
	if err != nil || stop.Status != "" {
		return op.EventPoll{Status: stop.Status, EventID: stop.EventID, OccurredAt: stop.OccurredAt}, err
	}
	if len(wait.busIDs) == 0 {
		return op.EventPoll{}, nil
	}
	marks, err := o.svc.readManagedWatermarks(ctx, wait)
	if err != nil {
		return op.EventPoll{}, err
	}
	res, err := o.svc.inspectReadyEvents(ctx, wait, marks)
	if errors.Is(err, store.ErrProjectionBehind) {
		return op.EventPoll{}, nil
	}
	if err != nil || !res.Occurred || res.Event == nil {
		return op.EventPoll{}, err
	}
	if err = o.svc.authorizeManagedEventAwait(ctx, o.tenant, wait.key.SessionID, wait.parsedEvents); err != nil {
		return op.EventPoll{}, err
	}
	status := awaitEventHit
	if res.Event.CompletionSeq != nil {
		status = "completed"
	}
	return op.EventPoll{Status: status, EventID: res.Event.EventID, OccurredAt: res.Event.OccurredAt}, nil
}

func nonTurnIDs(events []eventbuspub.DynamicEventID) []string {
	var ids []string
	for _, ev := range events {
		if ev.Kind() != eventbuspub.KindTurnStopped {
			ids = append(ids, ev.String())
		}
	}
	return ids
}

func (s *Operator) inspectStops(ctx context.Context, tenant uuid.UUID, events []eventbuspub.DynamicEventID, ids []string, message string) (managedEventAwaitReceipt, error) {
	for _, id := range events {
		if id.Kind() != eventbuspub.KindTurnStopped {
			continue
		}
		stop, err := s.events.InspectTurnStop(ctx, s.pool, s.store, tenant, id)
		if err != nil {
			return managedEventAwaitReceipt{}, err
		}
		if stop.Status != "" {
			return managedEventAwaitReceipt{
				Status: stop.Status, Timestamp: s.currentTime().UTC(), Events: ids,
				EventID: id.String(), OccurredAt: stop.Event.OccurredAt, Payload: stop.Event.Payload, Message: strings.TrimSpace(message),
			}, nil
		}
	}
	return managedEventAwaitReceipt{}, nil
}
