package eventbus

import (
	"context"
	"encoding/json/v2"
	"errors"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const turnClosed = "closed"

// TurnStop is empty while the exact target can still close. A missing or
// expired address is a final answer but never an occurrence.
type TurnStop struct {
	Status string
	Event  domain.DynamicEvent
}

func turnPosition(session domain.Session, target eventbuspub.Turn) string {
	switch {
	case target.Generation != session.CreatedAt.UnixMicro() || target.RevertClock != session.RevertClock:
		return "expired"
	case target.TurnClock > session.TurnClock && target.TurnClock-session.TurnClock > 1:
		return "not_found"
	case target.TurnClock > session.TurnClock || (target.TurnClock == session.TurnClock && session.TurnOpen):
		return "pending"
	default:
		return turnClosed
	}
}

// InspectTurnStop requires an already authorized session. Read the primary
// first: once the intent disappears, its publication has committed. Never
// hold a primary connection while waiting on the events database.
func (b *AgentEventBus) InspectTurnStop(ctx context.Context, pool db.TenantTransactor, st *store.Store, tenant uuid.UUID, id eventbuspub.DynamicEventID) (TurnStop, error) {
	target, ok := id.Turn()
	if !ok {
		return TurnStop{}, eventbuspub.ErrInvalidEventID
	}
	sid, _ := id.SessionID()
	address := id.String()
	var position string
	var intent domain.DynamicEventIntent
	var found bool
	err := db.WithinTenantReadOpts(ctx, pool, tenant, &db.TxOptions{IsoLevel: db.IsoRepeatableRead}, func(c context.Context, r db.Reader) error {
		session, readErr := st.GetSession(c, r, tenant, sid)
		if readErr != nil {
			return readErr
		}
		position = turnPosition(session, target)
		if position != turnClosed {
			return nil
		}
		intent, found, readErr = st.GetDynamicEventIntent(c, r, tenant, address)
		return readErr
	})
	if turncontrol.MissingSession(err) {
		position, err = "not_found", nil
	}
	if err != nil || position == "pending" {
		return TurnStop{}, err
	}
	ev := domain.DynamicEvent{TenantID: tenant, EventID: address}
	if position != turnClosed {
		return TurnStop{Status: position, Event: ev}, nil
	}
	now := time.Now().UTC()
	if b.cfg.Now != nil {
		now = b.cfg.Now().UTC()
	}
	if found {
		ev.Payload = intent.Payload
		ev.OccurredAt = &intent.CreatedAt
		ev.Deadline = new(intent.CreatedAt.Add(b.cfg.DefaultEventTTL))
	} else {
		retained, exists, readErr := b.GetEvent(ctx, tenant, address)
		if readErr != nil {
			return TurnStop{}, readErr
		}
		if exists {
			ev = retained
		}
	}
	return retainedStop(ev, now)
}

func retainedStop(ev domain.DynamicEvent, now time.Time) (TurnStop, error) {
	if ev.OccurredAt == nil || ev.Deadline == nil || !ev.Deadline.After(now) {
		return TurnStop{Status: "expired", Event: domain.DynamicEvent{TenantID: ev.TenantID, EventID: ev.EventID}}, nil
	}
	var payload domain.TurnStopPayload
	if json.Unmarshal(ev.Payload, &payload) != nil || payload.StoppedAt.IsZero() ||
		(payload.Status != "completed" && payload.Status != "parked" && payload.Status != "stopped") {
		return TurnStop{}, errors.New("invalid retained turn stop")
	}
	ev.OccurredAt = &payload.StoppedAt
	return TurnStop{Status: payload.Status, Event: ev}, nil
}
