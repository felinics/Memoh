package turncontrol

import (
	"context"
	"encoding/json/v2"
	"strings"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// OpeningControlStore is the narrow Redis turn-store contract for durable child startup delivery.
type OpeningControlStore interface {
	CheckAdmission(ctx context.Context, key store.TurnKey, c store.TurnControl) (store.AdmissionState, error)
	AdmitControl(ctx context.Context, key store.TurnKey, owner string, c store.TurnControl) (bool, error)
}

// EncodeSubagentOpening builds the client-scoped Redis control for a child subagent's opening task
// so operator fast-path admission and worker relay retries produce byte-identical receipts.
func EncodeSubagentOpening(start store.SubagentStart) (store.TurnControl, domain.WakeupReason, error) {
	if start.TenantID == uuid.Nil() || start.ChildSessionID.IsZero() || start.RequestID == uuid.Nil() {
		return store.TurnControl{}, "", Invalid("message_id", apperr.ViolationRequired, "subagent opening identity is required")
	}
	if strings.TrimSpace(start.OpeningText) == "" {
		return store.TurnControl{}, "", Invalid("text", apperr.ViolationRequired, "subagent opening text is required")
	}
	inputCmd := &op.InputCommand{Text: start.OpeningText}
	intent, err := json.Marshal(inputCmd)
	if err != nil {
		return store.TurnControl{}, "", apperr.Wrap(err, apperr.KindInternal, public.CodeInvalidPayload, "encode subagent opening intent")
	}
	payload, err := json.Marshal(Input{Text: start.OpeningText})
	if err != nil {
		return store.TurnControl{}, "", apperr.Wrap(err, apperr.KindInternal, public.CodeInvalidPayload, "encode subagent opening payload")
	}
	return store.TurnControl{
		Scope:             store.ScopeClient,
		MessageID:         start.RequestID.String(),
		ExpectedTurnClock: 1,
		Intent:            string(intent),
		Payload:           string(payload),
	}, domain.WakeupReasonSteer, nil
}

// DeliverOpeningControl idempotently admits a child subagent's client-scoped opening control into
// Redis and wakes the worker when unconsumed. It refuses to enqueue behind an unrelated owner.
func DeliverOpeningControl(
	ctx context.Context,
	turns OpeningControlStore,
	enqueue domain.WakeupHandler,
	key store.TurnKey,
	ctrl store.TurnControl,
	reason domain.WakeupReason,
) error {
	if turns == nil || enqueue == nil {
		return apperr.New(apperr.KindPrecondition, public.CodeStoreFailed, "turn coordination is not configured")
	}
	state, err := turns.CheckAdmission(ctx, key, ctrl)
	if err != nil {
		return err
	}
	if state.Admitted {
		if state.Consumed {
			return nil
		}
		return Wake(ctx, enqueue, key, reason)
	}
	if state.Current != "" {
		return store.ErrTurnConflict
	}
	wake, admitErr := turns.AdmitControl(ctx, key, "", ctrl)
	if admitErr != nil {
		prior, checkErr := turns.CheckAdmission(ctx, key, ctrl)
		if checkErr == nil && prior.Admitted {
			if prior.Consumed {
				return nil
			}
			return Wake(ctx, enqueue, key, reason)
		}
		return admitErr
	}
	if !wake {
		return nil
	}
	return Wake(ctx, enqueue, key, reason)
}
