package store

import (
	"context"
	"encoding/json/v2"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

// recordTurnStop runs only on an open-to-closed edge, under the closing
// transaction's row lock. Never infer an old stop from a newer history head.
func (s *Store) recordTurnStop(ctx context.Context, tx db.Tx, tenant uuid.UUID, id public.SessionID) error {
	if !s.completionIntentsEnabled {
		return nil
	}
	session, err := s.GetSession(ctx, tx, tenant, id)
	if err != nil {
		return err
	}
	state, _, err := s.loadLockedProjection(ctx, raw.UnwrapTx(tx), tenant, id, session.HeadCommitIndex, "failed to project stopped turn")
	if err != nil {
		return err
	}
	ev, err := eventbus.TurnStopped(id, eventbus.Turn{
		Generation: session.CreatedAt.UnixMicro(), RevertClock: session.RevertClock, TurnClock: session.TurnClock,
	})
	if err != nil {
		return err
	}
	status := "stopped"
	switch state.Stage {
	case domain.StateStageCompletedSuccess, domain.StateStageCompletedFailure:
		status = "completed"
	default:
		if len(state.PendingCalls) != 0 {
			status = "parked"
		}
	}
	payload, err := json.Marshal(domain.TurnStopPayload{Status: status, StoppedAt: session.UpdatedAt.UTC()})
	if err != nil {
		return err
	}
	inserted, err := s.InsertDynamicEventIntent(ctx, tx, domain.DynamicEventIntent{
		TenantID: tenant, EventID: ev.String(), EventKind: ev.Kind(), OwnerSessionID: &id,
		CreatedAt: session.UpdatedAt, Payload: payload,
	})
	if err != nil || !inserted {
		return err
	}
	return s.triggerDynamicEventRelayTx(ctx, tx, tenant, ev.String())
}
